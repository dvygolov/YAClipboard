package clipimg

import (
	"encoding/binary"
	"image"
	"image/color"
	"testing"
)

func sampleImage() *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	img.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 255, B: 0, A: 255})
	img.SetNRGBA(2, 0, color.NRGBA{R: 0, G: 0, B: 255, A: 255})
	img.SetNRGBA(0, 1, color.NRGBA{R: 10, G: 20, B: 30, A: 255})
	img.SetNRGBA(1, 1, color.NRGBA{R: 40, G: 50, B: 60, A: 128})
	img.SetNRGBA(2, 1, color.NRGBA{R: 70, G: 80, B: 90, A: 0})
	return img
}

func TestDIBRoundTrip(t *testing.T) {
	img := sampleImage()
	decoded, err := DecodeDIB(EncodeDIB(img))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Bounds() != image.Rect(0, 0, 3, 2) {
		t.Fatalf("bounds %v", decoded.Bounds())
	}
	for y := 0; y < 2; y++ {
		for x := 0; x < 3; x++ {
			want := img.NRGBAAt(x, y)
			if want.A != 255 {
				continue // CF_DIB composites transparency over white
			}
			got := color.NRGBAModel.Convert(decoded.At(x, y)).(color.NRGBA)
			if got.R != want.R || got.G != want.G || got.B != want.B || got.A != 255 {
				t.Fatalf("pixel %d,%d = %+v, want %+v", x, y, got, want)
			}
		}
	}
}

func TestDIBV5KeepsAlpha(t *testing.T) {
	img := sampleImage()
	decoded, err := DecodeDIB(EncodeDIBV5(img))
	if err != nil {
		t.Fatal(err)
	}
	got := color.NRGBAModel.Convert(decoded.At(1, 1)).(color.NRGBA)
	want := img.NRGBAAt(1, 1)
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDIB24WithPadding(t *testing.T) {
	// 3 px wide, 24 bpp: each row is padded to 12 bytes, exactly one padding
	// byte per row. Height is negative (top-down) as some apps write it.
	const w, h, row = 3, 2, 12
	b := make([]byte, 40+row*h)
	binary.LittleEndian.PutUint32(b[0:], 40)
	binary.LittleEndian.PutUint32(b[4:], w)
	hh := int32(-h)
	binary.LittleEndian.PutUint32(b[8:], uint32(hh))
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 24)
	// BGR pixels, top row then bottom row
	copy(b[40:], []byte{0, 0, 255, 0, 255, 0, 255, 0, 0})
	copy(b[40+row:], []byte{9, 9, 9, 8, 8, 8, 7, 7, 7})
	decoded, err := DecodeDIB(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := color.NRGBAModel.Convert(decoded.At(0, 0)).(color.NRGBA); got.R != 255 || got.G != 0 {
		t.Fatalf("pixel 0,0 = %+v", got)
	}
	if got := color.NRGBAModel.Convert(decoded.At(2, 1)).(color.NRGBA); got.R != 7 || got.B != 7 {
		t.Fatalf("pixel 2,1 = %+v", got)
	}
}

func TestDIB8Palette(t *testing.T) {
	const w, h, row = 2, 1, 4
	b := make([]byte, 40+256*4+row*h)
	binary.LittleEndian.PutUint32(b[0:], 40)
	binary.LittleEndian.PutUint32(b[4:], w)
	binary.LittleEndian.PutUint32(b[8:], h)
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 8)
	// palette entry 1 = pure red (BGRA)
	pal := b[40:]
	pal[4], pal[5], pal[6] = 0, 0, 255
	px := b[40+256*4:]
	px[0], px[1] = 1, 0
	decoded, err := DecodeDIB(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := color.NRGBAModel.Convert(decoded.At(0, 0)).(color.NRGBA); got.R != 255 {
		t.Fatalf("pixel = %+v", got)
	}
}
