//go:build windows

package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/dvygolov/yaclipboard/internal/clipimg"
	"github.com/dvygolov/yaclipboard/internal/store"
	"github.com/dvygolov/yaclipboard/internal/win"
)

// These tests touch the real clipboard, so they are only built for Windows and
// are not part of the Linux CI run (which executes ./internal/...).

func TestClipboardTextRoundTrip(t *testing.T) {
	initClipboardFormats()
	want := "YAClipboard test 你好\r\nвторая строка"
	if !writeClipboard(&store.Item{Kind: "text", Text: want}) {
		t.Fatal("write failed")
	}
	got, _ := readClipboard()
	if got == nil {
		t.Fatal("nothing read back")
	}
	if got.Text != want {
		t.Fatalf("text = %q, want %q", got.Text, want)
	}
	if got.Kind != "text" {
		t.Fatalf("kind = %q", got.Kind)
	}
}

func TestClipboardRichRoundTrip(t *testing.T) {
	initClipboardFormats()
	html := "<html><body><!--StartFragment--><b>bold</b> tail<!--EndFragment--></body></html>"
	rtf := `{\rtf1\ansi bold}`
	it := &store.Item{Kind: "rich", Text: "bold tail", HTML: html, RTF: rtf}
	if !writeClipboard(it) {
		t.Fatal("write failed")
	}
	got, _ := readClipboard()
	if got == nil {
		t.Fatal("nothing read back")
	}
	if got.HTML != html {
		t.Fatalf("html = %q, want %q", got.HTML, html)
	}
	if got.RTF != rtf {
		t.Fatalf("rtf = %q, want %q", got.RTF, rtf)
	}
	if got.Text != "bold tail" {
		t.Fatalf("text = %q", got.Text)
	}
}

func TestKeyToUnicodeRussian(t *testing.T) {
	hkl := win.LoadLayout("00000419")
	if hkl == 0 {
		t.Skip("Russian layout is not installed")
	}
	r, ok := win.KeyToUnicode('B', 0x30, false, hkl)
	if !ok || r != 'и' {
		t.Fatalf("plain: got %q ok=%v, want и", r, ok)
	}
	r, ok = win.KeyToUnicode('B', 0x30, true, hkl)
	if !ok || r != 'И' {
		t.Fatalf("shift: got %q ok=%v, want И", r, ok)
	}
}

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 7), G: uint8(y * 9), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestClipboardPNGRoundTrip(t *testing.T) {
	initClipboardFormats()
	data := makePNG(t, 40, 30)
	it := &store.Item{Kind: "image", Image: data, Width: 40, Height: 30}
	if !writeClipboard(it) {
		t.Fatal("write failed")
	}
	got, _ := readClipboard()
	if got == nil {
		t.Fatal("nothing read back")
	}
	if got.Kind != "image" || got.Width != 40 || got.Height != 30 {
		t.Fatalf("got kind=%q %dx%d", got.Kind, got.Width, got.Height)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(got.Image))
	if err != nil || cfg.Width != 40 {
		t.Fatalf("png back: %v %+v", err, cfg)
	}
}

// TestClipboardDIBOnly writes only CF_DIB (no PNG helper format), which is what
// most native applications put on the clipboard, and expects the DIB decoder
// to recover the image.
func TestClipboardDIBOnly(t *testing.T) {
	initClipboardFormats()
	img := image.NewNRGBA(image.Rect(0, 0, 17, 9))
	for y := 0; y < 9; y++ {
		for x := 0; x < 17; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 200, G: uint8(x * 10), B: uint8(y * 20), A: 255})
		}
	}
	dib := clipimg.EncodeDIB(img)
	if !win.OpenClipboard() {
		t.Fatal("open failed")
	}
	win.EmptyClipboard()
	ok := win.ClipboardSetData(win.CF_DIB, dib)
	win.CloseClipboard()
	if !ok {
		t.Fatal("set CF_DIB failed")
	}
	got, _ := readClipboard()
	if got == nil {
		t.Fatal("nothing read back")
	}
	if !got.finishImage() {
		t.Fatal("DIB decode failed")
	}
	if got.Width != 17 || got.Height != 9 {
		t.Fatalf("got %dx%d", got.Width, got.Height)
	}
	if len(got.Image) == 0 {
		t.Fatal("no PNG produced")
	}
}
