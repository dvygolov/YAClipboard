// Package clipimg converts between Windows device independent bitmaps (the
// CF_DIB / CF_DIBV5 clipboard formats) and Go images. It is pure Go so the
// conversion is unit tested on any platform.
package clipimg

import (
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
)

const (
	biRGB         = 0
	biBitfields   = 3
	biAlphaFields = 6
)

var errUnsupported = errors.New("clipimg: unsupported DIB")

// DecodeDIB parses a packed clipboard DIB (BITMAPINFOHEADER, V4, V5 or the old
// core header) into an NRGBA image. The header size is taken from the data,
// which is what every clipboard producer relies on.
func DecodeDIB(b []byte) (image.Image, error) {
	if len(b) < 12 {
		return nil, errUnsupported
	}
	hdr := binary.LittleEndian.Uint32(b[0:4])
	var (
		w, h      int
		bitCount  int
		comp      uint32
		clrUsed   uint32
		masks     [4]uint32
		pixelOff  int
		hasAlphaM bool
	)
	if hdr == 12 { // BITMAPCOREHEADER
		w = int(int16(binary.LittleEndian.Uint16(b[4:6])))
		h = int(int16(binary.LittleEndian.Uint16(b[6:8])))
		bitCount = int(binary.LittleEndian.Uint16(b[10:12]))
		comp = biRGB
		pixelOff = 12
		if bitCount <= 8 {
			n := 1 << bitCount
			pixelOff += n * 3
		}
	} else {
		if len(b) < 40 {
			return nil, errUnsupported
		}
		w = int(int32(binary.LittleEndian.Uint32(b[4:8])))
		h = int(int32(binary.LittleEndian.Uint32(b[8:12])))
		bitCount = int(binary.LittleEndian.Uint16(b[14:16]))
		comp = binary.LittleEndian.Uint32(b[16:20])
		clrUsed = binary.LittleEndian.Uint32(b[32:36])
		headerLen := int(hdr)
		if headerLen > len(b) {
			return nil, errUnsupported
		}
		pixelOff = headerLen
		if bitCount <= 8 {
			n := int(clrUsed)
			if n == 0 {
				n = 1 << bitCount
			}
			pixelOff += n * 4
		}
		if (comp == biBitfields || comp == biAlphaFields) && headerLen == 40 {
			if len(b) < 52 {
				return nil, errUnsupported
			}
			masks[0] = binary.LittleEndian.Uint32(b[40:44])
			masks[1] = binary.LittleEndian.Uint32(b[44:48])
			masks[2] = binary.LittleEndian.Uint32(b[48:52])
			pixelOff += 12
		}
		if headerLen >= 108 {
			masks[0] = binary.LittleEndian.Uint32(b[40:44])
			masks[1] = binary.LittleEndian.Uint32(b[44:48])
			masks[2] = binary.LittleEndian.Uint32(b[48:52])
			masks[3] = binary.LittleEndian.Uint32(b[52:56])
			hasAlphaM = masks[3] != 0
		}
	}
	if comp == 4 || comp == 5 { // BI_JPEG / BI_PNG
		return nil, errUnsupported
	}
	if comp != biRGB && comp != biBitfields && comp != biAlphaFields {
		return nil, errUnsupported
	}
	topDown := h < 0
	if h < 0 {
		h = -h
	}
	if w <= 0 || h <= 0 || w > 20000 || h > 20000 {
		return nil, errUnsupported
	}
	if int64(w)*int64(h) > 100_000_000 {
		return nil, errUnsupported
	}
	if masks[0] == 0 && masks[1] == 0 && masks[2] == 0 {
		switch bitCount {
		case 16:
			masks = [4]uint32{0x7C00, 0x03E0, 0x001F, 0}
		case 32:
			masks = [4]uint32{0x00FF0000, 0x0000FF00, 0x000000FF, 0xFF000000}
			hasAlphaM = comp != biRGB
		}
	}

	rowSize := ((w*bitCount + 31) / 32) * 4
	if pixelOff <= 0 || rowSize <= 0 || pixelOff+rowSize*h > len(b) {
		return nil, errUnsupported
	}

	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	palette := readPalette(b, hdr, bitCount, clrUsed)
	for y := 0; y < h; y++ {
		srcRow := y
		if !topDown {
			srcRow = h - 1 - y
		}
		row := b[pixelOff+srcRow*rowSize:]
		for x := 0; x < w; x++ {
			var c color.NRGBA
			switch bitCount {
			case 32:
				px := binary.LittleEndian.Uint32(row[x*4:])
				c = color.NRGBA{
					R: extract(px, masks[0]),
					G: extract(px, masks[1]),
					B: extract(px, masks[2]),
					A: 255,
				}
				if hasAlphaM {
					c.A = extract(px, masks[3])
				} else if comp == biAlphaFields {
					c.A = byte(px >> 24)
				}
			case 24:
				c = color.NRGBA{R: row[x*3+2], G: row[x*3+1], B: row[x*3], A: 255}
			case 16:
				px := uint32(binary.LittleEndian.Uint16(row[x*2:]))
				c = color.NRGBA{
					R: extract(px, masks[0]),
					G: extract(px, masks[1]),
					B: extract(px, masks[2]),
					A: 255,
				}
			case 8:
				if len(palette) == 0 {
					return nil, errUnsupported
				}
				c = palette[int(row[x])]
			case 4:
				if len(palette) == 0 {
					return nil, errUnsupported
				}
				idx := row[x/2]
				if x%2 == 0 {
					idx >>= 4
				} else {
					idx &= 0x0F
				}
				c = palette[int(idx)]
			case 1:
				if len(palette) == 0 {
					return nil, errUnsupported
				}
				idx := (row[x/8] >> (7 - uint(x%8))) & 1
				c = palette[int(idx)]
			default:
				return nil, errUnsupported
			}
			img.SetNRGBA(x, y, c)
		}
	}
	return img, nil
}

func readPalette(b []byte, hdr uint32, bitCount int, clrUsed uint32) []color.NRGBA {
	if bitCount > 8 {
		return nil
	}
	var off, entry int
	var n int
	if hdr == 12 {
		off = 12
		entry = 3
		n = 1 << bitCount
	} else {
		n = int(clrUsed)
		if n == 0 {
			n = 1 << bitCount
		}
		off = int(hdr)
		entry = 4
	}
	if off+n*entry > len(b) {
		return nil
	}
	out := make([]color.NRGBA, n)
	for i := 0; i < n; i++ {
		p := b[off+i*entry:]
		out[i] = color.NRGBA{R: p[2], G: p[1], B: p[0], A: 255}
	}
	return out
}

func extract(px, mask uint32) byte {
	if mask == 0 {
		return 0
	}
	shift := 0
	for mask&(1<<uint(shift)) == 0 && shift < 32 {
		shift++
	}
	m := mask >> uint(shift)
	v := (px & mask) >> uint(shift)
	// Scale the field up to 8 bits without floating point.
	max := m
	return byte((v*255 + max/2) / max)
}

// EncodeDIB returns a bottom-up 32 bpp CF_DIB block with a plain 40 byte
// header. Transparent pixels are composited over white because the classic
// DIB format has no reliable alpha channel.
func EncodeDIB(img image.Image) []byte {
	src := toNRGBA(img)
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	rowSize := w * 4
	out := make([]byte, 40+rowSize*h)
	binary.LittleEndian.PutUint32(out[0:], 40)
	binary.LittleEndian.PutUint32(out[4:], uint32(w))
	binary.LittleEndian.PutUint32(out[8:], uint32(h))
	binary.LittleEndian.PutUint16(out[12:], 1)
	binary.LittleEndian.PutUint16(out[14:], 32)
	// compression, size image, palette fields stay zero
	write32(out[20:], uint32(rowSize*h))
	for y := 0; y < h; y++ {
		row := out[40+(h-1-y)*rowSize:]
		for x := 0; x < w; x++ {
			c := src.NRGBAAt(b.Min.X+x, b.Min.Y+y)
			r, g, bl := compositeWhite(c)
			row[x*4] = bl
			row[x*4+1] = g
			row[x*4+2] = r
			row[x*4+3] = 255
		}
	}
	return out
}

// EncodeDIBV5 is the alpha preserving variant: a 124 byte BITMAPV5HEADER with
// BGRA masks and non-premultiplied pixels, bottom-up.
func EncodeDIBV5(img image.Image) []byte {
	src := toNRGBA(img)
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	rowSize := w * 4
	out := make([]byte, 124+rowSize*h)
	binary.LittleEndian.PutUint32(out[0:], 124)
	binary.LittleEndian.PutUint32(out[4:], uint32(w))
	binary.LittleEndian.PutUint32(out[8:], uint32(h))
	binary.LittleEndian.PutUint16(out[12:], 1)
	binary.LittleEndian.PutUint16(out[14:], 32)
	binary.LittleEndian.PutUint32(out[16:], biBitfields)
	write32(out[20:], uint32(rowSize*h))
	write32(out[40:], 0x00FF0000) // red
	write32(out[44:], 0x0000FF00) // green
	write32(out[48:], 0x000000FF) // blue
	write32(out[52:], 0xFF000000) // alpha
	write32(out[56:], 0x73524742) // bV5CSType: 'sRGB'
	for y := 0; y < h; y++ {
		row := out[124+(h-1-y)*rowSize:]
		for x := 0; x < w; x++ {
			c := src.NRGBAAt(b.Min.X+x, b.Min.Y+y)
			row[x*4] = c.B
			row[x*4+1] = c.G
			row[x*4+2] = c.R
			row[x*4+3] = c.A
		}
	}
	return out
}

func compositeWhite(c color.NRGBA) (byte, byte, byte) {
	if c.A == 255 {
		return c.R, c.G, c.B
	}
	a := uint32(c.A)
	return byte((uint32(c.R)*a + 255*(255-a)) / 255),
		byte((uint32(c.G)*a + 255*(255-a)) / 255),
		byte((uint32(c.B)*a + 255*(255-a)) / 255)
}

func toNRGBA(img image.Image) *image.NRGBA {
	if n, ok := img.(*image.NRGBA); ok {
		return n
	}
	b := img.Bounds()
	n := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(n, n.Bounds(), img, b.Min, draw.Src)
	return n
}

func write32(dst []byte, v uint32) { binary.LittleEndian.PutUint32(dst, v) }
