//go:build windows

package main

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/dvygolov/yaclipboard/internal/store"
	"github.com/dvygolov/yaclipboard/internal/win"
)

// The history window is painted by hand with GDI: one borderless top level
// window, no toolkit, a frame that appears in a few milliseconds and looks the
// same on every monitor. The design follows the modern clipboard palettes
// (Raycast, Windows 11 Win+V, Paste): a rounded search field, generous rows
// with a coloured type tile, a rounded selection and keycap hints.

const (
	msgThumb   = win.WM_APP + 50
	msgPreview = win.WM_APP + 51

	timerBlink = 1
	timerFlash = 2
)

const (
	uiPad     = 16
	uiFieldH  = 46
	uiRowH    = 62
	uiMaxRows = 9
	uiThumb   = 38
	uiFooter  = 34
	uiPinW    = 34
)

var (
	colBg          = rgb(0x17, 0x18, 0x1C)
	colField       = rgb(0x23, 0x25, 0x2C)
	colFieldBorder = rgb(0x36, 0x3B, 0x47)
	colBorder      = rgb(0x2A, 0x2D, 0x35)
	colText        = rgb(0xF4, 0xF5, 0xF7)
	colDim         = rgb(0x99, 0x9F, 0xAB)
	colAccent      = rgb(0x6E, 0xA8, 0xFE)
	colAccentDim   = rgb(0x3B, 0x55, 0x80)
	colSel         = rgb(0x25, 0x2C, 0x3A)
	colSelBorder   = rgb(0x3D, 0x50, 0x70)
	colHover       = rgb(0x1F, 0x21, 0x27)
	colPin         = rgb(0xF5, 0xB3, 0x3D)
	colError       = rgb(0xFF, 0x8A, 0x8A)
	colTooltip     = rgb(0x26, 0x29, 0x32)
	colKeycap      = rgb(0x2C, 0x30, 0x39)
	colKeycapEdge  = rgb(0x3C, 0x41, 0x4D)
)

func rgb(r, g, b uint8) uint32 {
	return uint32(r) | uint32(g)<<8 | uint32(b)<<16
}

type listRow struct {
	m     store.Meta
	title string
	sub   string
	thumb *win.MemDC
}

type thumbResult struct {
	id    int64
	img   *image.NRGBA
	large bool
}

// UI owns the history window, the query and the filtered list.
type UI struct {
	app  *App
	hwnd win.HWND

	all    []store.Meta
	rows   []listRow
	sel    int
	scroll int

	query []rune

	fontTitle win.HFONT
	fontSub   win.HFONT
	fontQuery win.HFONT
	fontKey   win.HFONT

	dpi     uint32
	layout  uintptr
	width   int32
	height  int32
	visible int

	thumbs       map[int64]*win.MemDC
	thumbMu      sync.Mutex
	thumbPending map[int64]bool
	thumbCh      chan thumbResult

	previews       map[int64]*win.MemDC
	previewPending map[int64]bool

	monitor     win.Monitor
	hoverRow    int
	mouseInside bool
	mouseX      int32
	mouseY      int32
	caretOn     bool
	flashText   string
}

func newUI(app *App) *UI {
	return &UI{
		app:            app,
		thumbs:         make(map[int64]*win.MemDC),
		thumbPending:   make(map[int64]bool),
		thumbCh:        make(chan thumbResult, 64),
		previews:       make(map[int64]*win.MemDC),
		previewPending: make(map[int64]bool),
		hoverRow:       -1,
		monitor:        win.Monitor{Full: win.Rect(0, 0, 1920, 1080), Work: win.Rect(0, 0, 1920, 1040)},
	}
}

func (u *UI) create(icon win.HICON) error {
	h := win.CreateWindow(windowClass, appName,
		win.WS_EX_TOOLWINDOW|win.WS_EX_TOPMOST,
		win.WS_POPUP,
		0, 0, 640, 400, u.wndProc)
	if h == 0 {
		return fmt.Errorf("could not create the window")
	}
	u.hwnd = h
	win.EnableDarkTitlebar(h, true)
	win.SetRoundCorners(h)
	return nil
}

func (u *UI) currentID() int64 {
	if u.sel >= 0 && u.sel < len(u.rows) {
		return u.rows[u.sel].m.ID
	}
	return 0
}

func (u *UI) toggle() {
	if u.app.keysToUI.Load() {
		u.hide()
		return
	}
	u.app.showHistory()
}

func (u *UI) show() {
	if u.hwnd == 0 {
		return
	}
	pt := win.CursorPos()
	winDpi := win.DPIForWindow(u.hwnd)
	if winDpi == 0 {
		winDpi = win.SystemDPI()
	}
	if m, ok := win.MonitorInfo(win.MonitorFromPoint(pt)); ok {
		u.monitor = m
		u.dpi = win.DPIForMonitor(m.Handle, winDpi)
	} else {
		u.dpi = winDpi
	}
	u.rebuildFonts()
	u.visible = uiMaxRows
	u.applyWidth()

	u.query = nil
	u.sel = 0
	u.scroll = 0
	u.hoverRow = -1
	u.layout = win.ForegroundLayout()
	u.reload(0)
	u.resizeToContent()
	u.place()
	win.EnsureForeground(u.hwnd)
	win.InvalidateRect(u.hwnd, nil, false)
	win.UpdateWindow(u.hwnd)
	u.caretOn = true
	win.SetTimer(u.hwnd, timerBlink, 530)
	logf("window: shown visible=%v focus=%#x ui=%#x rect=%v", win.IsWindowVisible(u.hwnd), win.GetFocus(), u.hwnd, win.GetWindowRectOf(u.hwnd))
}

func (u *UI) hide() {
	if u.hwnd != 0 {
		win.KillTimer(u.hwnd, timerBlink)
		win.ShowWindow(u.hwnd, win.SW_HIDE)
		u.app.keysToUI.Store(false)
		logf("window: hidden")
	}
}

func (u *UI) applyWidth() {
	u.width = u.scale(int32(u.app.windowWidth()))
	work := u.monitor.Work
	if work.Width() < u.width+u.scale(40) {
		u.width = work.Width() - u.scale(40)
	}
	if u.width < u.scale(360) {
		u.width = u.scale(360)
	}
}

func (u *UI) scale(v int32) int32 {
	if u.dpi == 0 {
		return v
	}
	return int32(math.Round(float64(v) * float64(u.dpi) / 96.0))
}

func (u *UI) rebuildFonts() {
	for _, f := range []win.HFONT{u.fontTitle, u.fontSub, u.fontQuery, u.fontKey} {
		if f != 0 {
			win.DeleteObject(win.HGDIOBJ(f))
		}
	}
	const family = "Segoe UI"
	u.fontTitle = win.Font{Name: family, Height: -u.scale(15), Weight: win.FW_MEDIUM}.HFONT()
	u.fontSub = win.Font{Name: family, Height: -u.scale(12)}.HFONT()
	u.fontQuery = win.Font{Name: family, Height: -u.scale(17)}.HFONT()
	u.fontKey = win.Font{Name: family, Height: -u.scale(11), Weight: win.FW_MEDIUM}.HFONT()
}

// reload reads the metadata rows and keeps the selection on keepID when it is
// still in the list.
func (u *UI) reload(keepID int64) {
	metas, err := u.app.store.List()
	if err != nil {
		logf("store: list failed: %v", err)
		return
	}
	u.all = metas
	u.applyFilter(keepID)
}

func (u *UI) applyFilter(keepID int64) {
	q := strings.ToLower(string(u.query))
	rows := make([]listRow, 0, len(u.all))
	for _, m := range u.all {
		if q != "" && !strings.Contains(strings.ToLower(m.Text+" "+m.Search), q) {
			continue
		}
		title, sub := describe(m)
		u.thumbMu.Lock()
		thumb := u.thumbs[m.ID]
		u.thumbMu.Unlock()
		rows = append(rows, listRow{m: m, title: title, sub: sub, thumb: thumb})
	}
	u.rows = rows
	if keepID != 0 {
		for i := range rows {
			if rows[i].m.ID == keepID {
				u.sel = i
				break
			}
		}
	}
	if u.sel >= len(rows) {
		u.sel = len(rows) - 1
	}
	if u.sel < 0 {
		u.sel = 0
	}
	u.scrollToSel()
	u.queueThumbs()
}

func (u *UI) queueThumbs() {
	box := u.scale(uiThumb)
	for _, r := range u.rows {
		if r.m.Kind != "image" {
			continue
		}
		id := r.m.ID
		u.thumbMu.Lock()
		_, have := u.thumbs[id]
		pending := u.thumbPending[id]
		if !have && !pending {
			u.thumbPending[id] = true
		}
		u.thumbMu.Unlock()
		if !have && !pending {
			go u.loadThumb(id, box)
		}
	}
}

func (u *UI) loadThumb(id int64, box int32) {
	it, err := u.app.store.Get(id)
	if err == nil && len(it.Image) > 0 {
		if img, err := png.Decode(bytes.NewReader(it.Image)); err == nil {
			u.thumbCh <- thumbResult{id: id, img: fitImage(img, box, box)}
		}
	}
	win.PostMessage(u.hwnd, msgThumb, 0, 0)
}

func (u *UI) drainThumbs() {
	round := u.scale(8)
	for {
		select {
		case r := <-u.thumbCh:
			dc := win.MemDCFromImage(r.img)
			if dc != nil {
				dc.RoundCorners(round)
			}
			u.thumbMu.Lock()
			delete(u.thumbPending, r.id)
			if r.large {
				if old := u.previews[r.id]; old != nil {
					old.Close()
				}
				u.previews[r.id] = dc
			} else {
				if old := u.thumbs[r.id]; old != nil {
					old.Close()
				}
				u.thumbs[r.id] = dc
			}
			u.thumbMu.Unlock()
			if !r.large {
				for i := range u.rows {
					if u.rows[i].m.ID == r.id {
						u.rows[i].thumb = dc
					}
				}
			}
		default:
			return
		}
	}
}

func (u *UI) queuePreview(id int64) {
	boxW, boxH := u.scale(420), u.scale(280)
	u.thumbMu.Lock()
	_, have := u.previews[id]
	pending := u.previewPending[id]
	if !have && !pending {
		u.previewPending[id] = true
	}
	u.thumbMu.Unlock()
	if !have && !pending {
		go u.loadPreview(id, boxW, boxH)
	}
}

func (u *UI) loadPreview(id int64, boxW, boxH int32) {
	it, err := u.app.store.Get(id)
	if err == nil && len(it.Image) > 0 {
		if img, err := png.Decode(bytes.NewReader(it.Image)); err == nil {
			u.thumbCh <- thumbResult{id: id, img: fitImage(img, boxW, boxH), large: true}
		}
	}
	win.PostMessage(u.hwnd, msgPreview, 0, 0)
}

// fitImage scales src to fit inside maxW x maxH, preserving the aspect ratio.
func fitImage(src image.Image, maxW, maxH int32) *image.NRGBA {
	b := src.Bounds()
	sw, sh := int32(b.Dx()), int32(b.Dy())
	if sw <= 0 || sh <= 0 {
		return nil
	}
	scale := math.Min(float64(maxW)/float64(sw), float64(maxH)/float64(sh))
	w := int32(math.Max(1, math.Round(float64(sw)*scale)))
	h := int32(math.Max(1, math.Round(float64(sh)*scale)))
	dst := image.NewNRGBA(image.Rect(0, 0, int(w), int(h)))
	for y := int32(0); y < h; y++ {
		sy := b.Min.Y + int(float64(y)*float64(sh)/float64(h))
		for x := int32(0); x < w; x++ {
			sx := b.Min.X + int(float64(x)*float64(sw)/float64(w))
			dst.Set(int(x), int(y), src.At(sx, sy))
		}
	}
	return dst
}

func (u *UI) resizeToContent() {
	h := u.contentHeight()
	if h == u.height {
		return
	}
	u.height = h
	u.place()
}

func (u *UI) contentHeight() int32 {
	work := u.monitor.Work
	maxH := work.Height() - u.scale(40)
	top := u.scale(uiPad + uiFieldH + 6)
	footer := u.scale(uiFooter)
	avail := maxH - top - footer - u.scale(uiPad)
	u.visible = int(avail / u.scale(uiRowH))
	if u.visible < 1 {
		u.visible = 1
	}
	if u.visible > uiMaxRows {
		u.visible = uiMaxRows
	}
	n := len(u.rows)
	if n == 0 {
		// Keep room for the empty-state illustration and its two lines.
		n = 3
	}
	if n > u.visible {
		n = u.visible
	}
	return top + int32(n)*u.scale(uiRowH) + footer + u.scale(uiPad)
}

func (u *UI) place() {
	work := u.monitor.Work
	x := work.Left + (work.Width()-u.width)/2
	y := work.Top + (work.Height()-u.height)/2
	if y < work.Top+u.scale(10) {
		y = work.Top + u.scale(10)
	}
	if y+u.height > work.Bottom-u.scale(10) {
		y = work.Bottom - u.height - u.scale(10)
	}
	win.SetWindowPos(u.hwnd, win.HWND(win.HWND_TOPMOST), x, y, u.width, u.height,
		win.SWP_SHOWWINDOW|win.SWP_NOACTIVATE)
}

// ---- keys ------------------------------------------------------------------

// isPrintableKey reports whether a virtual key produces a character. Those
// keys are left to WM_CHAR so the active keyboard layout and IME apply.
func isPrintableKey(vk uint32) bool {
	if vk >= 'A' && vk <= 'Z' || vk >= '0' && vk <= '9' {
		return true
	}
	if vk >= win.VK_NUMPAD0 && vk <= win.VK_NUMPAD0+9 {
		return true
	}
	switch vk {
	case win.VK_SPACE, win.VK_OEM_MINUS, win.VK_OEM_PLUS, win.VK_OEM_COMMA,
		win.VK_OEM_PERIOD, win.VK_OEM_1, win.VK_OEM_2, win.VK_OEM_3,
		win.VK_OEM_4, win.VK_OEM_5, win.VK_OEM_6, win.VK_OEM_7:
		return true
	}
	return false
}

// handlesKey reports whether the history window consumes a key while it is
// open. Global shortcuts (PrintScreen, function keys, ...) are passed through.
func handlesKey(vk uint32, ctrl bool) bool {
	if ctrl {
		return vk == 'P'
	}
	if vk >= 'A' && vk <= 'Z' || vk >= '0' && vk <= '9' {
		return true
	}
	if vk >= win.VK_NUMPAD0 && vk <= win.VK_NUMPAD0+9 {
		return true
	}
	switch vk {
	case win.VK_SPACE, win.VK_RETURN, win.VK_ESCAPE, win.VK_BACK, win.VK_TAB,
		win.VK_UP, win.VK_DOWN, win.VK_LEFT, win.VK_RIGHT, win.VK_HOME,
		win.VK_END, win.VK_PRIOR, win.VK_NEXT, win.VK_DELETE,
		win.VK_OEM_MINUS, win.VK_OEM_PLUS, win.VK_OEM_COMMA, win.VK_OEM_PERIOD,
		win.VK_OEM_1, win.VK_OEM_2, win.VK_OEM_3, win.VK_OEM_4, win.VK_OEM_5,
		win.VK_OEM_6, win.VK_OEM_7:
		return true
	}
	return false
}

func (u *UI) onKey(vk, scan uint32, ctrl, shift, alt bool) {
	if ctrl {
		if vk == 'P' {
			u.togglePin()
		}
		return
	}
	switch vk {
	case win.VK_ESCAPE:
		u.app.post(umHide, 0, 0)
	case win.VK_BACK:
		u.backspace()
	case win.VK_UP:
		u.moveSelection(-1)
	case win.VK_DOWN, win.VK_TAB:
		u.moveSelection(1)
	case win.VK_PRIOR:
		u.moveSelection(-u.visible)
	case win.VK_NEXT:
		u.moveSelection(u.visible)
	case win.VK_HOME:
		u.sel = 0
		u.scrollToSel()
		win.InvalidateRect(u.hwnd, nil, false)
	case win.VK_END:
		u.sel = len(u.rows) - 1
		u.scrollToSel()
		win.InvalidateRect(u.hwnd, nil, false)
	case win.VK_RETURN:
		u.activate()
	case win.VK_DELETE:
		u.deleteSelected()
	default:
		r, ok := win.KeyToUnicode(vk, scan, shift, u.layout)
		if !ok {
			r, ok = fallbackRune(vk, shift)
		}
		if ok {
			u.onChar(r)
		}
	}
}

func (u *UI) onChar(r rune) {
	if r < 0x20 {
		return
	}
	if len(u.query) > 200 {
		return
	}
	u.query = append(u.query, r)
	u.applyFilter(0)
	u.resizeToContent()
	win.InvalidateRect(u.hwnd, nil, false)
}

func (u *UI) backspace() {
	if len(u.query) > 0 {
		u.query = u.query[:len(u.query)-1]
		u.applyFilter(0)
		u.resizeToContent()
		win.InvalidateRect(u.hwnd, nil, false)
	}
}

func (u *UI) moveSelection(delta int) {
	if len(u.rows) == 0 {
		return
	}
	u.sel += delta
	if u.sel < 0 {
		u.sel = len(u.rows) - 1
	}
	if u.sel >= len(u.rows) {
		u.sel = 0
	}
	u.scrollToSel()
	win.InvalidateRect(u.hwnd, nil, false)
}

func (u *UI) scrollToSel() {
	if u.sel < u.scroll {
		u.scroll = u.sel
	}
	if u.visible > 0 && u.sel >= u.scroll+u.visible {
		u.scroll = u.sel - u.visible + 1
	}
}

// ---- actions ---------------------------------------------------------------

func (u *UI) selected() *store.Meta {
	if u.sel < 0 || u.sel >= len(u.rows) {
		return nil
	}
	return &u.rows[u.sel].m
}

func (u *UI) activate() {
	m := u.selected()
	if m == nil {
		return
	}
	u.app.copyToClipboard(*m, true)
}

func (u *UI) togglePin() {
	m := u.selected()
	if m == nil {
		return
	}
	u.app.setPinned(m.ID, !m.Pinned)
	u.reload(m.ID)
	u.resizeToContent()
	win.InvalidateRect(u.hwnd, nil, false)
}

func (u *UI) deleteSelected() {
	m := u.selected()
	if m == nil {
		return
	}
	id := m.ID
	next := u.sel
	if err := u.app.store.Delete(id); err != nil {
		u.flash("Could not delete: " + err.Error())
		return
	}
	logf("store: deleted %d", id)
	u.reload(0)
	if next >= len(u.rows) {
		next = len(u.rows) - 1
	}
	if next < 0 {
		next = 0
	}
	u.sel = next
	u.scrollToSel()
	u.resizeToContent()
	win.InvalidateRect(u.hwnd, nil, false)
}

func (u *UI) flash(msg string) {
	u.flashText = msg
	win.InvalidateRect(u.hwnd, nil, false)
	win.SetTimer(u.hwnd, timerFlash, 1600)
}

// ---- window procedure ------------------------------------------------------

func (u *UI) wndProc(h win.HWND, msg uint32, wp, lp uintptr) uintptr {
	switch msg {
	case win.WM_PAINT:
		u.paint(h)
		return 0
	case win.WM_ERASEBKGND:
		return 1
	case win.WM_KEYDOWN, win.WM_SYSKEYDOWN:
		return 0 // navigation comes through the global hook
	case win.WM_CHAR:
		if debugHotkey {
			logf("debug: wm_char wp=%#x", wp)
		}
		if u.app.keysToUI.Load() {
			u.onChar(rune(wp))
		}
		return 0
	case win.WM_MOUSEWHEEL:
		if int16(uint16(wp>>16)) > 0 {
			u.moveSelection(-3)
		} else {
			u.moveSelection(3)
		}
		return 0
	case win.WM_MOUSEMOVE:
		u.onMouseMove(lp)
		return 0
	case win.WM_LBUTTONDOWN:
		u.onClick(lp)
		return 0
	case win.WM_RBUTTONUP:
		u.onRightClick(lp)
		return 0
	case win.WM_MOUSELEAVE:
		u.hoverRow = -1
		u.mouseInside = false
		win.InvalidateRect(h, nil, false)
		return 0
	case msgThumb, msgPreview:
		u.drainThumbs()
		win.InvalidateRect(h, nil, false)
		return 0
	case win.WM_TIMER:
		switch wp {
		case timerBlink:
			u.caretOn = !u.caretOn
			win.InvalidateRect(h, nil, false)
		case timerFlash:
			win.KillTimer(h, timerFlash)
			u.flashText = ""
			win.InvalidateRect(h, nil, false)
		}
		return 0
	case win.WM_KILLFOCUS:
		return 0
	case win.WM_DPICHANGED:
		u.dpi = uint32(uint16(wp))
		u.rebuildFonts()
		if m, ok := win.MonitorInfo(win.MonitorFromWindow(h)); ok {
			u.monitor = m
		}
		u.applyWidth()
		u.resizeToContent()
		return 0
	}
	return win.DefWindowProc(h, msg, wp, lp)
}

func (u *UI) onMouseMove(lp uintptr) {
	if !u.mouseInside {
		u.mouseInside = true
		win.TrackMouseLeave(u.hwnd)
	}
	x := int32(int16(uint32(lp)))
	y := int32(int16(uint32(lp >> 16)))
	u.mouseX, u.mouseY = x, y
	row := u.rowAt(y)
	if row != u.hoverRow {
		u.hoverRow = row
		if row >= 0 && row < len(u.rows) && u.rows[row].m.Kind == "image" {
			u.queuePreview(u.rows[row].m.ID)
		}
		win.InvalidateRect(u.hwnd, nil, false)
	}
}

func (u *UI) rowAt(y int32) int {
	top := u.scale(uiPad + uiFieldH + 6)
	if y < top {
		return -1
	}
	idx := int((y - top) / u.scale(uiRowH))
	idx += u.scroll
	if idx < 0 || idx >= len(u.rows) {
		return -1
	}
	if idx >= u.scroll+u.visible {
		return -1
	}
	return idx
}

func (u *UI) onClick(lp uintptr) {
	x := int32(int16(uint32(lp)))
	y := int32(int16(uint32(lp >> 16)))
	row := u.rowAt(y)
	if row < 0 {
		return
	}
	u.sel = row
	if u.pinHit(x) {
		u.togglePin()
		return
	}
	u.activate()
}

func (u *UI) pinHit(x int32) bool {
	if x < 0 {
		return false
	}
	right := u.width - u.scale(uiPad)
	return x >= right-u.scale(uiPinW) && x <= right
}

func (u *UI) onRightClick(lp uintptr) {
	y := int32(int16(uint32(lp >> 16)))
	row := u.rowAt(y)
	if row < 0 {
		return
	}
	u.sel = row
	m := u.rows[row].m
	menu := win.NewPopupMenu()
	defer menu.Destroy()
	menu.Add(1, "Copy", false)
	if m.Pinned {
		menu.Add(2, "Unpin", false)
	} else {
		menu.Add(2, "Pin", false)
	}
	menu.Add(3, "Delete", false)
	switch menu.Track(u.hwnd) {
	case 1:
		u.app.copyToClipboard(m, false)
	case 2:
		u.togglePin()
	case 3:
		u.deleteSelected()
	}
}

// ---- painting --------------------------------------------------------------

func (u *UI) paint(h win.HWND) {
	dc, ps := win.BeginPaint(h)
	defer win.EndPaint(h, &ps)
	r := win.GetClientRect(h)
	right, bottom := int32(r.Right), int32(r.Bottom)

	win.SolidRect(dc, r, colBg)
	pen := win.Pen(colBorder, 1)
	win.Line(dc, r.Left, r.Top, right-1, r.Top, pen)
	win.Line(dc, right-1, r.Top, right-1, bottom-1, pen)
	win.Line(dc, right-1, bottom-1, r.Left, bottom-1, pen)
	win.Line(dc, r.Left, bottom-1, r.Left, r.Top, pen)
	win.DeleteObject(win.HGDIOBJ(pen))

	pad := u.scale(uiPad)
	field := win.Rect(pad, pad, right-pad, pad+u.scale(uiFieldH))
	u.paintField(dc, field)

	top := pad + u.scale(uiFieldH+6)
	u.paintRows(dc, top, right, bottom)
	u.paintFooter(dc, right, bottom)
	u.paintScrollbar(dc, top, right, bottom-u.scale(uiFooter)-pad)
	u.paintTooltip(dc, right, bottom)
}

func (u *UI) roundRect(dc win.HDC, r win.RECT, radius int, fill, border uint32) {
	brush := win.SolidBrush(fill)
	pen := win.Pen(fill, 1)
	if border != 0 {
		pen = win.Pen(border, 1)
	}
	win.RoundRect(dc, r, radius, pen, brush)
	win.DeleteObject(win.HGDIOBJ(brush))
	win.DeleteObject(win.HGDIOBJ(pen))
}

func (u *UI) textCentered(dc win.HDC, s string, r win.RECT, font win.HFONT, color uint32) int32 {
	w := win.TextWidth(dc, s, font)
	h := win.TextHeight(dc, font)
	x := r.Left + (r.Width()-w)/2
	y := r.Top + (r.Height()-h)/2
	return win.Text(dc, s, x, y, font, color, win.DT_LEFT, r.Width())
}

func (u *UI) ellipsize(dc win.HDC, s string, font win.HFONT, width int32) string {
	if width <= 0 {
		return ""
	}
	if win.TextWidth(dc, s, font) <= width {
		return s
	}
	r := []rune(s)
	lo, hi := 0, len(r)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if win.TextWidth(dc, string(r[:mid])+"…", font) <= width {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if lo <= 0 {
		return "…"
	}
	return string(r[:lo]) + "…"
}

func (u *UI) paintField(dc win.HDC, r win.RECT) {
	u.roundRect(dc, r, int(u.scale(11)), colField, colFieldBorder)

	// magnifier
	cx := r.Left + u.scale(22)
	cy := r.Top + r.Height()/2
	rad := u.scale(6)
	pen := win.Pen(colDim, 2)
	brush := win.SolidBrush(colField)
	win.Ellipse(dc, win.Rect(cx-rad, cy-rad, cx+rad, cy+rad), pen, brush)
	win.Line(dc, cx+rad-1, cy+rad-1, cx+rad+u.scale(4), cy+rad+u.scale(4), pen)
	win.DeleteObject(win.HGDIOBJ(brush))
	win.DeleteObject(win.HGDIOBJ(pen))

	textX := r.Left + u.scale(44)
	maxW := r.Right - textX - u.scale(16)
	text := string(u.query)
	if len(u.query) > 0 {
		shown := u.ellipsize(dc, text, u.fontQuery, maxW-u.scale(4))
		h := win.TextHeight(dc, u.fontQuery)
		top := r.Top + (r.Height()-h)/2
		end := win.Text(dc, shown, textX, top, u.fontQuery, colText, win.DT_LEFT, maxW)
		if u.caretOn {
			u.caret(dc, end+u.scale(2), r)
		}
	} else if u.caretOn {
		u.caret(dc, textX, r)
	}
}

func (u *UI) caret(dc win.HDC, x int32, field win.RECT) {
	h := field.Height() / 2
	win.SolidRect(dc, win.Rect(x, field.Top+(field.Height()-h)/2, x+u.scale(2), field.Top+(field.Height()+h)/2), colAccent)
}

func (u *UI) paintRows(dc win.HDC, top, right, bottom int32) {
	pad := u.scale(uiPad)
	rowH := u.scale(uiRowH)
	listBottom := bottom - u.scale(uiFooter) - pad

	if len(u.rows) == 0 {
		u.paintEmpty(dc, top, right, listBottom)
		return
	}

	last := u.scroll + u.visible
	if last > len(u.rows) {
		last = len(u.rows)
	}
	icon := u.scale(uiThumb)
	for i := u.scroll; i < last; i++ {
		y := top + int32(i-u.scroll)*rowH
		rowRect := win.Rect(pad+u.scale(2), y+u.scale(2), right-pad-u.scale(2), y+rowH-u.scale(2))
		if i == u.sel {
			u.roundRect(dc, rowRect, int(u.scale(10)), colSel, colSelBorder)
			bar := win.Rect(rowRect.Left+u.scale(3), rowRect.Top+u.scale(11), rowRect.Left+u.scale(6), rowRect.Bottom-u.scale(11))
			u.roundRect(dc, bar, int(u.scale(2)), colAccent, 0)
		} else if i == u.hoverRow {
			u.roundRect(dc, rowRect, int(u.scale(10)), colHover, 0)
		}

		row := u.rows[i]
		ix := pad + u.scale(14)
		iy := y + (rowH-icon)/2
		if row.thumb != nil {
			win.AlphaBlit(dc, ix, iy, row.thumb, 255)
		} else {
			drawKindIcon(dc, ix, iy, icon, row.m.Kind)
		}

		textX := ix + icon + u.scale(14)
		textW := right - pad - u.scale(uiPinW) - u.scale(6) - textX
		titleH := win.TextHeight(dc, u.fontTitle)
		subH := win.TextHeight(dc, u.fontSub)
		gap := u.scale(3)
		block := titleH + gap + subH
		blockTop := y + (rowH-block)/2
		win.Text(dc, u.ellipsize(dc, row.title, u.fontTitle, textW), textX, blockTop, u.fontTitle, colText, win.DT_LEFT, textW)
		win.Text(dc, u.ellipsize(dc, row.sub, u.fontSub, textW), textX, blockTop+titleH+gap, u.fontSub, colDim, win.DT_LEFT, textW)

		if row.m.Pinned {
			u.drawBookmark(dc, right-pad-u.scale(20), y+rowH/2, u.scale(9), u.scale(13), colPin)
		} else if i == u.hoverRow {
			u.drawBookmark(dc, right-pad-u.scale(20), y+rowH/2, u.scale(9), u.scale(13), mix(colDim, 0.25))
		}
	}
}

func (u *UI) drawBookmark(dc win.HDC, cx, cy, halfW, halfH int32, color uint32) {
	pts := []win.Point{
		{X: cx - halfW, Y: cy - halfH},
		{X: cx + halfW, Y: cy - halfH},
		{X: cx + halfW, Y: cy + halfH},
		{X: cx, Y: cy + halfH - halfH/2},
		{X: cx - halfW, Y: cy + halfH},
	}
	brush := win.SolidBrush(color)
	pen := win.Pen(color, 1)
	win.Polygon(dc, pts, pen, brush)
	win.DeleteObject(win.HGDIOBJ(brush))
	win.DeleteObject(win.HGDIOBJ(pen))
}

func (u *UI) paintEmpty(dc win.HDC, top, right, bottom int32) {
	pad := u.scale(uiPad)
	centerX := (pad + right - pad) / 2
	centerY := (top + bottom) / 2
	icon := u.scale(54)

	// clipboard pictogram
	board := win.Rect(centerX-icon/2, centerY-icon/2-u.scale(6), centerX+icon/2, centerY+icon/2-u.scale(6))
	u.roundRect(dc, board, int(u.scale(9)), mix(colAccent, 0.80), mix(colAccent, 0.55))
	clip := win.Rect(centerX-icon/5, board.Top-u.scale(3), centerX+icon/5, board.Top+u.scale(5))
	u.roundRect(dc, clip, int(u.scale(3)), mix(colAccent, 0.65), mix(colAccent, 0.45))
	for i := 0; i < 3; i++ {
		yy := board.Top + u.scale(15) + int32(i)*u.scale(8)
		win.SolidRect(dc, win.Rect(board.Left+u.scale(11), yy, board.Right-u.scale(11)-(int32(i)*u.scale(7)), yy+u.scale(2)), mix(colAccent, 0.45))
	}

	title := "History is empty"
	hint := "Copy something and it will appear here"
	if len(u.query) > 0 {
		title = "No matches"
		hint = "Try a different query"
	}
	tw := win.TextWidth(dc, title, u.fontTitle)
	win.Text(dc, title, centerX-tw/2, board.Bottom+u.scale(14), u.fontTitle, colText, win.DT_LEFT, right)
	hw := win.TextWidth(dc, hint, u.fontSub)
	win.Text(dc, hint, centerX-hw/2, board.Bottom+u.scale(14)+win.TextHeight(dc, u.fontTitle)+u.scale(4), u.fontSub, colDim, win.DT_LEFT, right)
}

func (u *UI) paintFooter(dc win.HDC, right, bottom int32) {
	pad := u.scale(uiPad)
	y := bottom - u.scale(uiFooter)
	if u.flashText != "" {
		win.Text(dc, u.flashText, pad+u.scale(2), y, u.fontSub, colError, win.DT_LEFT, right-pad*2)
		return
	}
	kh := u.scale(19)
	ky := y + (u.scale(uiFooter)-kh)/2
	x := pad + u.scale(2)
	hintRight := right - pad - u.scale(74)
	x = u.hint(dc, x, ky, "Enter", "paste", hintRight)
	x = u.hint(dc, x, ky, "Del", "delete", hintRight)
	u.hint(dc, x, ky, "Ctrl+P", "pin", hintRight)

	if len(u.rows) > 0 {
		count := fmt.Sprintf("%d / %d", u.sel+1, len(u.rows))
		win.Text(dc, count, right-pad-u.scale(70), y+u.scale(2), u.fontSub, colDim, win.DT_RIGHT, u.scale(70))
	}
}

func (u *UI) hint(dc win.HDC, x, y int32, key, label string, limit int32) int32 {
	kw := win.TextWidth(dc, key, u.fontKey) + u.scale(12)
	kh := u.scale(19)
	if x+kw > limit {
		return x
	}
	cap := win.Rect(x, y, x+kw, y+kh)
	u.roundRect(dc, cap, int(u.scale(5)), colKeycap, colKeycapEdge)
	u.textCentered(dc, key, cap, u.fontKey, colText)
	x += kw + u.scale(5)
	win.Text(dc, label, x, y+(kh-win.TextHeight(dc, u.fontSub))/2, u.fontSub, colDim, win.DT_LEFT, limit-x)
	return x + win.TextWidth(dc, label, u.fontSub) + u.scale(14)
}

func (u *UI) paintScrollbar(dc win.HDC, top, right, bottom int32) {
	total := len(u.rows)
	if total <= u.visible || bottom <= top {
		return
	}
	trackH := bottom - top
	thumbH := int32(int64(trackH) * int64(u.visible) / int64(total))
	if thumbH < u.scale(24) {
		thumbH = u.scale(24)
	}
	scrollable := total - u.visible
	if scrollable < 1 {
		scrollable = 1
	}
	thumbY := top + int32(int64(trackH-thumbH)*int64(u.scroll)/int64(scrollable))
	x := right - u.scale(6)
	u.roundRect(dc, win.Rect(x, thumbY, x+u.scale(4), thumbY+thumbH), int(u.scale(2)), colBorder, 0)
}

func (u *UI) paintTooltip(dc win.HDC, right, bottom int32) {
	if u.hoverRow < 0 || u.hoverRow >= len(u.rows) {
		return
	}
	row := u.rows[u.hoverRow]
	pad := u.scale(uiPad)

	var preview *win.MemDC
	if row.m.Kind == "image" {
		u.thumbMu.Lock()
		preview = u.previews[row.m.ID]
		u.thumbMu.Unlock()
	}

	if preview != nil {
		boxW := preview.Width + u.scale(20)
		boxH := preview.Height + u.scale(44)
		x, y := u.tooltipPos(boxW, boxH, right, bottom)
		u.roundRect(dc, win.Rect(x, y, x+boxW, y+boxH), int(u.scale(10)), colTooltip, colFieldBorder)
		win.AlphaBlit(dc, x+u.scale(10), y+u.scale(10), preview, 255)
		caption := fmt.Sprintf("%d × %d  ·  %s", row.m.Width, row.m.Height, humanSize(row.m.ImageSize))
		win.Text(dc, caption, x+u.scale(10), y+preview.Height+u.scale(18), u.fontSub, colDim, win.DT_LEFT, boxW-u.scale(20))
		return
	}

	text := tooltipText(row.m)
	if text == "" {
		return
	}
	boxW := u.scale(460)
	if boxW > right-pad*2 {
		boxW = right - pad*2
	}
	innerW := boxW - u.scale(20)
	maxH := bottom - pad*2
	headerH := win.TextHeight(dc, u.fontSub) + u.scale(8)
	lines := u.wrapText(dc, text, u.fontSub, innerW)
	lineH := win.TextHeight(dc, u.fontSub)
	if lineH <= 0 {
		lineH = u.scale(14)
	}
	maxLines := int((maxH - headerH - u.scale(20)) / lineH)
	if maxLines < 1 {
		maxLines = 1
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		if len(lines) > 0 {
			lines[len(lines)-1] = u.ellipsize(dc, lines[len(lines)-1]+"…", u.fontSub, innerW)
		}
	}
	boxH := headerH + int32(len(lines))*lineH + u.scale(18)
	x, y := u.tooltipPos(boxW, boxH, right, bottom)
	u.roundRect(dc, win.Rect(x, y, x+boxW, y+boxH), int(u.scale(10)), colTooltip, colFieldBorder)

	label := typeLabel(row.m.Kind)
	win.Text(dc, label, x+u.scale(10), y+u.scale(8), u.fontSub, colAccent, win.DT_LEFT, innerW)
	ty := y + u.scale(8) + headerH
	for _, line := range lines {
		win.Text(dc, line, x+u.scale(10), ty, u.fontSub, colText, win.DT_LEFT, innerW)
		ty += lineH
	}
}

func (u *UI) tooltipPos(boxW, boxH, right, bottom int32) (int32, int32) {
	pad := u.scale(uiPad)
	x := u.mouseX + u.scale(14)
	y := u.mouseY + u.scale(20)
	if x+boxW > right-pad {
		x = u.mouseX - boxW - u.scale(14)
	}
	if y+boxH > bottom-pad {
		y = u.mouseY - boxH - u.scale(14)
	}
	if x < pad {
		x = pad
	}
	if y < pad {
		y = pad
	}
	return x, y
}

func (u *UI) wrapText(dc win.HDC, text string, font win.HFONT, width int32) []string {
	if width <= 0 {
		return nil
	}
	widths := make(map[rune]int32, 96)
	runeWidth := func(r rune) int32 {
		if w, ok := widths[r]; ok {
			return w
		}
		w := win.TextWidth(dc, string(r), font)
		widths[r] = w
		return w
	}
	var out []string
	for _, para := range strings.Split(text, "\n") {
		var line []rune
		var lineW int32
		flush := func() {
			out = append(out, strings.TrimRight(string(line), " "))
			line = nil
			lineW = 0
		}
		for _, r := range para {
			w := runeWidth(r)
			if r == ' ' {
				if lineW > 0 {
					line = append(line, r)
					lineW += w
				}
				continue
			}
			if lineW+w > width && len(line) > 0 {
				if i := lastSpace(line); i > 0 {
					rest := append([]rune(nil), line[i+1:]...)
					out = append(out, string(line[:i]))
					line = rest
					lineW = 0
					for _, rr := range rest {
						lineW += runeWidth(rr)
					}
				} else {
					flush()
				}
			}
			line = append(line, r)
			lineW += w
		}
		flush()
	}
	return out
}

func lastSpace(r []rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if r[i] == ' ' {
			return i
		}
	}
	return -1
}

// ---- descriptors -----------------------------------------------------------

func typeLabel(kind string) string {
	switch kind {
	case "image":
		return "Image"
	case "rich":
		return "Rich text"
	case "files":
		return "Files"
	default:
		return "Text"
	}
}

func describe(m store.Meta) (string, string) {
	stamp := formatTime(m.CreatedAt)
	switch m.Kind {
	case "image":
		return fmt.Sprintf("Image %d × %d", m.Width, m.Height),
			fmt.Sprintf("PNG  ·  %s  ·  %s", stamp, humanSize(m.ImageSize))
	case "files":
		title := "Files"
		if len(m.Files) > 0 {
			title = baseName(m.Files[0])
			if len(m.Files) > 1 {
				title += fmt.Sprintf("  +%d", len(m.Files)-1)
			}
		}
		return title, fmt.Sprintf("Files (%d)  ·  %s", len(m.Files), stamp)
	case "rich":
		title := oneLine(m.Text)
		if title == "" {
			title = "Formatted text"
		}
		return title, "Rich text  ·  " + stamp
	default:
		return oneLine(m.Text), fmt.Sprintf("Text  ·  %s  ·  %s", stamp, humanSize(len(m.Text)))
	}
}

func tooltipText(m store.Meta) string {
	var s string
	switch m.Kind {
	case "files":
		limit := len(m.Files)
		if limit > 20 {
			limit = 20
		}
		s = strings.Join(m.Files[:limit], "\n")
		if len(m.Files) > limit {
			s += fmt.Sprintf("\n… and %d more", len(m.Files)-limit)
		}
	case "image":
		s = fmt.Sprintf("Image %d × %d\n%s", m.Width, m.Height, humanSize(m.ImageSize))
	default:
		s = m.Text
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > 2000 {
		s = truncateRunes(s, 2000) + "…"
	}
	return s
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return ""
	}
	return truncateRunes(s, 300)
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func baseName(p string) string {
	p = strings.TrimRight(p, `\/`)
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("02.01 15:04")
}

func humanSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// fallbackRune covers the US layout for the cases ToUnicodeEx cannot answer
// (a thread that is not foreground has no reliable keyboard state).
func fallbackRune(vk uint32, shift bool) (rune, bool) {
	switch {
	case vk >= 'A' && vk <= 'Z':
		if shift {
			return rune(vk), true
		}
		return rune('a' + vk - 'A'), true
	case vk >= '0' && vk <= '9':
		digits := "0123456789"
		shifted := ")!@#$%^&*("
		if shift {
			return rune(shifted[vk-'0']), true
		}
		return rune(digits[vk-'0']), true
	}
	switch vk {
	case win.VK_SPACE:
		return ' ', true
	case win.VK_OEM_MINUS:
		if shift {
			return '_', true
		}
		return '-', true
	case win.VK_OEM_PLUS:
		if shift {
			return '+', true
		}
		return '=', true
	case win.VK_OEM_COMMA:
		return ',', true
	case win.VK_OEM_PERIOD:
		return '.', true
	case win.VK_OEM_2:
		if shift {
			return '?', true
		}
		return '/', true
	case win.VK_OEM_3:
		if shift {
			return '~', true
		}
		return '`', true
	case win.VK_OEM_1:
		if shift {
			return ':', true
		}
		return ';', true
	case win.VK_OEM_7:
		if shift {
			return '"', true
		}
		return '\'', true
	case win.VK_OEM_4:
		if shift {
			return '{', true
		}
		return '[', true
	case win.VK_OEM_5:
		if shift {
			return '|', true
		}
		return '\\', true
	case win.VK_OEM_6:
		if shift {
			return '}', true
		}
		return ']', true
	}
	return 0, false
}
