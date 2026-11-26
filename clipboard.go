//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/dvygolov/yaclipboard/internal/clipimg"
	"github.com/dvygolov/yaclipboard/internal/store"
	"github.com/dvygolov/yaclipboard/internal/win"
)

// Clipboard reading and writing. One snapshot copies every format the source
// offered; the formats the history understands are text, HTML, RTF, images
// (PNG or DIB) and file lists. Everything else is ignored.

const maxImageBytes = 32 << 20

type clipFormats struct {
	html, rtf, png  uint32
	ignore, exclude uint32
	canHistory      uint32
}

var (
	formats     clipFormats
	formatsOnce sync.Once
)

func initClipboardFormats() {
	formatsOnce.Do(func() {
		formats.html = win.RegisterClipboardFormat("HTML Format")
		formats.rtf = win.RegisterClipboardFormat("Rich Text Format")
		formats.png = win.RegisterClipboardFormat("PNG")
		formats.ignore = win.RegisterClipboardFormat("Clipboard Viewer Ignore")
		formats.exclude = win.RegisterClipboardFormat("ExcludeClipboardContentFromMonitorProcessing")
		formats.canHistory = win.RegisterClipboardFormat("CanIncludeInClipboardHistory")
	})
}

// Clip is one clipboard snapshot in the form the history stores.
type Clip struct {
	Kind   string // text, rich, image, files
	Text   string
	HTML   string
	RTF    string
	Image  []byte // PNG
	dib    []byte // raw DIB waiting for the worker to convert it
	Files  []string
	Width  int
	Height int
}

// readClipboard snapshots the clipboard and turns it into a Clip. It returns
// nil when the clipboard holds nothing worth keeping (or asks not to be
// tracked, as password managers do).
func readClipboard() (*Clip, uint32) {
	// Presence checks first: the ignore markers need no payload, and the
	// clipboard must not be opened twice in a row.
	if formats.ignore != 0 && win.ClipboardHasFormat(formats.ignore) {
		return nil, 0
	}
	if formats.exclude != 0 && win.ClipboardHasFormat(formats.exclude) {
		return nil, 0
	}
	raw, seq := win.ClipboardSnapshot([]uint32{
		win.CF_UNICODETEXT, win.CF_TEXT, win.CF_HDROP,
		win.CF_DIBV5, win.CF_DIB,
		formats.html, formats.rtf, formats.png, formats.canHistory,
	})
	if raw == nil {
		return nil, 0
	}
	if v, ok := formatDword(raw, formats.canHistory); ok && v == 0 {
		return nil, seq
	}

	c := &Clip{}
	if b, ok := raw[win.CF_UNICODETEXT]; ok {
		c.Text = utf16ToString(b)
	} else if b, ok := raw[win.CF_TEXT]; ok {
		c.Text = win.AnsiToUTF8(b)
	}
	c.Text = strings.TrimRight(c.Text, "\x00")

	if b, ok := raw[formats.html]; ok && len(b) > 0 {
		c.HTML = string(b)
	}
	if b, ok := raw[formats.rtf]; ok && len(b) > 0 {
		c.RTF = string(b)
	}

	if b, ok := raw[formats.png]; ok {
		if cfg, err := png.DecodeConfig(bytes.NewReader(b)); err == nil && cfg.Width > 0 && cfg.Height > 0 &&
			int64(cfg.Width)*int64(cfg.Height) <= 100_000_000 {
			c.Image = b
			c.Width, c.Height = cfg.Width, cfg.Height
		}
	}
	if c.Image == nil {
		for _, f := range []uint32{win.CF_DIBV5, win.CF_DIB} {
			if b, ok := raw[f]; ok && len(b) >= 40 {
				// Decoding and PNG encoding happen in the worker: a 4K
				// screenshot must not stall the message loop.
				c.dib = b
				break
			}
		}
	}
	if len(c.Image) > maxImageBytes {
		c.Image = nil
	}
	if b, ok := raw[win.CF_HDROP]; ok {
		c.Files = parseHDROP(b)
	}

	switch {
	case len(c.Files) > 0:
		c.Kind = "files"
	case len(c.Image) > 0 || len(c.dib) > 0:
		c.Kind = "image"
	case c.HTML != "" || c.RTF != "":
		c.Kind = "rich"
	case c.Text != "":
		c.Kind = "text"
	default:
		return nil, seq
	}
	if c.Kind == "rich" && strings.TrimSpace(c.Text) == "" {
		c.Text = plainFromHTML(c.HTML)
	}
	return c, seq
}

// writeClipboard puts an entry back on the clipboard in every format it was
// captured with.
func writeClipboard(it *store.Item) bool {
	for attempt := 0; attempt < 10; attempt++ {
		if !win.OpenClipboard() {
			win.Sleep(12)
			continue
		}
		win.EmptyClipboard()
		ok := true
		if it.Text != "" {
			ok = win.ClipboardSetData(win.CF_UNICODETEXT, utf16Bytes(it.Text)) && ok
		}
		if it.HTML != "" {
			win.ClipboardSetData(formats.html, []byte(it.HTML))
		}
		if it.RTF != "" {
			win.ClipboardSetData(formats.rtf, []byte(it.RTF))
		}
		if len(it.Image) > 0 {
			if img, err := png.Decode(bytes.NewReader(it.Image)); err == nil {
				win.ClipboardSetData(formats.png, it.Image)
				win.ClipboardSetData(win.CF_DIB, clipimg.EncodeDIB(img))
				win.ClipboardSetData(win.CF_DIBV5, clipimg.EncodeDIBV5(img))
			}
		}
		if len(it.Files) > 0 {
			win.ClipboardSetData(win.CF_HDROP, encodeHDROP(it.Files))
		}
		win.CloseClipboard()
		if ok {
			return true
		}
		win.Sleep(20)
	}
	return false
}

func formatDword(raw map[uint32][]byte, f uint32) (uint32, bool) {
	b, ok := raw[f]
	if !ok || len(b) < 4 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(b), true
}

func utf16ToString(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	for len(u) > 0 && u[len(u)-1] == 0 {
		u = u[:len(u)-1]
	}
	return string(utf16.Decode(u))
}

func utf16Bytes(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, (len(u)+1)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(out[i*2:], v)
	}
	return out
}

// parseHDROP reads a CF_HDROP block: a DROPFILES header followed by a double
// NUL terminated list of file names.
func parseHDROP(b []byte) []string {
	if len(b) < 20 {
		return nil
	}
	off := int(binary.LittleEndian.Uint32(b[0:4]))
	wide := binary.LittleEndian.Uint32(b[16:20]) != 0
	if off <= 0 || off >= len(b) {
		return nil
	}
	data := b[off:]
	var out []string
	if wide {
		var units []uint16
		for i := 0; i+1 < len(data); i += 2 {
			u := binary.LittleEndian.Uint16(data[i:])
			if u == 0 {
				if len(units) == 0 {
					break
				}
				out = append(out, string(utf16.Decode(units)))
				units = units[:0]
				continue
			}
			units = append(units, u)
		}
	} else {
		start := 0
		for i := 0; i < len(data); i++ {
			if data[i] != 0 {
				continue
			}
			if i == start {
				break
			}
			out = append(out, win.AnsiToUTF8(data[start:i]))
			start = i + 1
		}
	}
	return out
}

func encodeHDROP(files []string) []byte {
	var names []uint16
	for _, f := range files {
		names = append(names, utf16.Encode([]rune(f))...)
		names = append(names, 0)
	}
	names = append(names, 0)
	out := make([]byte, 20+len(names)*2)
	binary.LittleEndian.PutUint32(out[0:4], 20)
	binary.LittleEndian.PutUint32(out[16:20], 1)
	for i, u := range names {
		binary.LittleEndian.PutUint16(out[20+i*2:], u)
	}
	return out
}

// plainFromHTML is the fallback preview for rich content that carries no plain
// text: drop tags and decode the few entities that matter.
func plainFromHTML(s string) string {
	if s == "" {
		return ""
	}
	// The CF_HTML header is plain text lines; strip it before the tags.
	if i := strings.Index(s, "<!--StartFragment-->"); i >= 0 {
		s = s[i+len("<!--StartFragment-->"):]
	}
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch r {
		case '<':
			inTag = true
		case '>':
			inTag = false
			b.WriteByte(' ')
		default:
			if !inTag {
				b.WriteRune(r)
			}
		}
	}
	out := b.String()
	out = strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`).Replace(out)
	return strings.Join(strings.Fields(out), " ")
}

// finishImage converts a raw DIB snapshot into PNG. Called from the worker.
func (c *Clip) finishImage() bool {
	if c.Image != nil || len(c.dib) == 0 {
		return true
	}
	img, err := clipimg.DecodeDIB(c.dib)
	if err != nil {
		logf("clip: DIB decode failed (%d bytes): %v", len(c.dib), err)
		c.dib = nil
		return false
	}
	c.dib = nil
	var buf bytes.Buffer
	if png.Encode(&buf, img) != nil {
		return false
	}
	if buf.Len() > maxImageBytes {
		return false
	}
	c.Image = buf.Bytes()
	c.Width = img.Bounds().Dx()
	c.Height = img.Bounds().Dy()
	return true
}
