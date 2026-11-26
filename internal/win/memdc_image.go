//go:build windows

package win

import (
	"image"
	"image/draw"
	"unsafe"
)

// MemDCFromImage copies an image into a 32 bpp premultiplied BGRA surface so
// it can be composited with AlphaBlend. The source is treated as straight
// alpha, which is what PNG decoding produces.
func MemDCFromImage(src image.Image) *MemDC {
	if src == nil {
		return nil
	}
	b := src.Bounds()
	w, h := int32(b.Dx()), int32(b.Dy())
	if w <= 0 || h <= 0 {
		return nil
	}
	n := image.NewNRGBA(image.Rect(0, 0, int(w), int(h)))
	draw.Draw(n, n.Bounds(), src, b.Min, draw.Src)
	dc := NewMemDC(w, h)
	if dc == nil {
		return nil
	}
	for y := int32(0); y < h; y++ {
		for x := int32(0); x < w; x++ {
			off := (y*w + x) * 4
			i := n.Pix[y*int32(n.Stride)+x*4:]
			a := uint32(i[3])
			// AlphaBlend with AC_SRC_ALPHA expects premultiplied channels.
			*(*byte)(unsafe.Pointer(dc.Pixels + uintptr(off))) = byte(uint32(i[2]) * a / 255)
			*(*byte)(unsafe.Pointer(dc.Pixels + uintptr(off+1))) = byte(uint32(i[1]) * a / 255)
			*(*byte)(unsafe.Pointer(dc.Pixels + uintptr(off+2))) = byte(uint32(i[0]) * a / 255)
			*(*byte)(unsafe.Pointer(dc.Pixels + uintptr(off+3))) = byte(a)
		}
	}
	return dc
}

// RoundCorners clears the pixels outside a rounded rectangle, so a thumbnail
// composited with AlphaBlend gets soft round corners. The surface must be
// premultiplied BGRA (which MemDCFromImage produces).
func (m *MemDC) RoundCorners(radius int32) {
	if m == nil || m.DC == 0 || radius <= 0 {
		return
	}
	if radius*2 > m.Width {
		radius = m.Width / 2
	}
	if radius*2 > m.Height {
		radius = m.Height / 2
	}
	r2 := radius * radius
	for y := int32(0); y < m.Height; y++ {
		for x := int32(0); x < m.Width; x++ {
			if insideRound(x, y, m.Width, m.Height, radius, r2) {
				continue
			}
			off := (y*m.Width + x) * 4
			*(*byte)(unsafe.Pointer(m.Pixels + uintptr(off))) = 0
			*(*byte)(unsafe.Pointer(m.Pixels + uintptr(off+1))) = 0
			*(*byte)(unsafe.Pointer(m.Pixels + uintptr(off+2))) = 0
			*(*byte)(unsafe.Pointer(m.Pixels + uintptr(off+3))) = 0
		}
	}
}

func insideRound(x, y, w, h, r, r2 int32) bool {
	cx := clamp32(x, r, w-r-1)
	cy := clamp32(y, r, h-r-1)
	dx, dy := x-cx, y-cy
	return dx*dx+dy*dy <= r2
}

func clamp32(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
