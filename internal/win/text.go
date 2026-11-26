//go:build windows

package win

import (
	"syscall"
	"unsafe"
)

var (
	dllUser32Text = syscall.NewLazyDLL("user32.dll")

	pDrawTextWText = dllUser32Text.NewProc("DrawTextW")
)

// TextEllipsis draws one line clipped to width with a trailing ellipsis. The
// clipboard list uses it for previews of arbitrary length.
func TextEllipsis(dc HDC, s string, x, top, width int32, font HFONT, color uint32) {
	if font == 0 || dc == 0 || width <= 0 {
		return
	}
	units := syscall.StringToUTF16(s)
	if len(units) > 0 && units[len(units)-1] == 0 {
		units = units[:len(units)-1]
	}
	if len(units) == 0 {
		return
	}
	old := SelectObject(dc, HGDIOBJ(font))
	oldColor, _, _ := pSetTextColor.Call(uintptr(dc), uintptr(color))
	pSetBkMode.Call(uintptr(dc), TRANSPARENT)
	r := RECT{Left: x, Top: top, Right: x + width, Bottom: top + TextHeight(dc, font)}
	pDrawTextWText.Call(uintptr(dc), uintptr(unsafe.Pointer(&units[0])), ^uintptr(0),
		uintptr(unsafe.Pointer(&r)), DT_LEFT|DT_VCENTER|DT_SINGLELINE|DT_END_ELLIPSIS|DT_NOPREFIX)
	pSetTextColor.Call(uintptr(dc), oldColor)
	SelectObject(dc, old)
}

// Ellipse draws a filled ellipse.
func Ellipse(dc HDC, r RECT, pen HPEN, brush HBRUSH) {
	op := SelectObject(dc, HGDIOBJ(pen))
	ob := SelectObject(dc, HGDIOBJ(brush))
	pEllipse.Call(uintptr(dc), uintptr(r.Left), uintptr(r.Top), uintptr(r.Right), uintptr(r.Bottom))
	SelectObject(dc, op)
	SelectObject(dc, ob)
}

// MeasureWrapped returns the height TextWrapped needs for the given width.
func MeasureWrapped(dc HDC, s string, width int32, font HFONT) int32 {
	if dc == 0 || font == 0 || s == "" {
		return 0
	}
	units := syscall.StringToUTF16(s)
	if len(units) > 0 && units[len(units)-1] == 0 {
		units = units[:len(units)-1]
	}
	if len(units) == 0 {
		return 0
	}
	old := SelectObject(dc, HGDIOBJ(font))
	defer SelectObject(dc, old)
	r := RECT{Left: 0, Top: 0, Right: width, Bottom: 0}
	pDrawTextWText.Call(uintptr(dc), uintptr(unsafe.Pointer(&units[0])), ^uintptr(0),
		uintptr(unsafe.Pointer(&r)), DT_LEFT|DT_NOPREFIX|DT_WORDBREAK|DT_CALCRECT)
	return r.Bottom - r.Top
}

// Point is one vertex of a polygon in device pixels.
type Point struct{ X, Y int32 }

// Polygon draws a filled polygon with the given pen and brush.
func Polygon(dc HDC, pts []Point, pen HPEN, brush HBRUSH) {
	if len(pts) < 3 {
		return
	}
	op := SelectObject(dc, HGDIOBJ(pen))
	ob := SelectObject(dc, HGDIOBJ(brush))
	pPolygon.Call(uintptr(dc), uintptr(unsafe.Pointer(&pts[0])), uintptr(len(pts)))
	SelectObject(dc, op)
	SelectObject(dc, ob)
}
