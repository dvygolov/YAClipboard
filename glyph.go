//go:build windows

package main

import (
	"github.com/dvygolov/yaclipboard/internal/win"
)

// drawKindIcon paints the rounded type tile on the left of a row directly on
// the window DC. Drawing straight on the window (instead of into an offscreen
// DIB) keeps the monogram crisp and correctly centred, and avoids the alpha
// quirks of GDI text on 32 bpp surfaces.
func drawKindIcon(dc win.HDC, x, y, size int32, kind string) {
	if size <= 0 {
		return
	}
	color := kindColor(kind)
	rect := win.Rect(x, y, x+size, y+size)
	radius := int(float64(size) * 0.30)

	brush := win.SolidBrush(mix(color, 0.80))
	pen := win.Pen(mix(color, 0.62), 1)
	win.RoundRect(dc, rect, radius, pen, brush)
	win.DeleteObject(win.HGDIOBJ(brush))
	win.DeleteObject(win.HGDIOBJ(pen))

	if kind == "image" {
		drawPictureIcon(dc, x, y, size, color)
		return
	}
	letter := "T"
	switch kind {
	case "rich":
		letter = "R"
	case "files":
		letter = "F"
	}
	drawLetterIcon(dc, x, y, size, letter, color)
}

func drawLetterIcon(dc win.HDC, x, y, size int32, letter string, color uint32) {
	font := win.Font{Name: "Segoe UI", Height: -int32(float64(size) * 0.52), Weight: win.FW_SEMIBOLD}.HFONT()
	if font == 0 {
		return
	}
	defer win.DeleteObject(win.HGDIOBJ(font))
	tw := win.TextWidth(dc, letter, font)
	m := win.GetTextMetrics(dc, font)
	lineH := m.Ascent + m.Descent
	top := y + (size-lineH)/2
	win.Text(dc, letter, x+(size-tw)/2, top, font, color, win.DT_LEFT, size)
}

func drawPictureIcon(dc win.HDC, x, y, size int32, color uint32) {
	inset := float64(size) * 0.26
	left := x + int32(inset)
	right := x + size - int32(inset)
	top := y + int32(inset)
	base := y + size - int32(float64(size)*0.28)
	brush := win.SolidBrush(color)
	pen := win.Pen(color, 1)
	win.Polygon(dc, []win.Point{
		{X: left, Y: base},
		{X: left + (right-left)*38/100, Y: base - (base-top)*45/100},
		{X: left + (right-left)*66/100, Y: base},
	}, pen, brush)
	win.Polygon(dc, []win.Point{
		{X: left + (right-left)*34/100, Y: base},
		{X: left + (right-left)*62/100, Y: base - (base-top)*70/100},
		{X: right, Y: base},
	}, pen, brush)
	r := (right - left) / 6
	win.Ellipse(dc, win.Rect(right-r*2, top, right, top+r*2), pen, brush)
	win.DeleteObject(win.HGDIOBJ(brush))
	win.DeleteObject(win.HGDIOBJ(pen))
}

func kindColor(kind string) uint32 {
	switch kind {
	case "rich":
		return rgb(0xF5, 0xB3, 0x3D)
	case "files":
		return rgb(0x3D, 0xD6, 0x8C)
	case "image":
		return rgb(0xA7, 0x8B, 0xFA)
	default:
		return rgb(0x6E, 0xA8, 0xFE)
	}
}

// mix darkens a COLORREF by the given fraction (0..1).
func mix(c uint32, factor float64) uint32 {
	r := float64(c & 0xFF)
	g := float64((c >> 8) & 0xFF)
	b := float64((c >> 16) & 0xFF)
	r *= 1 - factor
	g *= 1 - factor
	b *= 1 - factor
	return uint32(r) | uint32(g)<<8 | uint32(b)<<16
}
