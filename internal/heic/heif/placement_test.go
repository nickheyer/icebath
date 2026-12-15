package heif

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

// placed builds an avif-branded container with a 4x2 AV1 primary item (essential av1C) and transformative
// properties applied in the given ipco index order: 3 is irot 1, 4 is imir 1, and 5 is a 3x2 clean aperture.
func placed(order ...byte) []byte {
	ftyp := box("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	clap := box("clap", be32(3), be32(1), be32(2), be32(1), be32(1), be32(2), be32(0), be32(1))
	ipco := box("ipco", box("av1C", []byte{0x81, 0, 0, 0}), full("ispe", 0, be32(4), be32(2)), box("irot", []byte{1}),
		box("imir", []byte{1}), clap)
	associations := []byte{0x81, 0x02}
	for _, index := range order {
		associations = append(associations, 0x80|index)
	}
	ipma := full("ipma", 0, be32(1), be16(1), append([]byte{byte(len(associations))}, associations...))
	return append(ftyp, full("meta", 0, full("pitm", 0, be16(1)), box("iprp", ipco, ipma))...)
}

// TestPlacementAppliesTransformsInTheirListedOrder reads placement metadata for an AV1 item and applies it
// to a 4x2 RGBA image, verifying that dimensions and pixel positions follow the listed transform order.
func TestPlacementAppliesTransformsInTheirListedOrder(t *testing.T) {
	for _, c := range []struct {
		name  string
		order []byte
		w, h  int
		want  [][]uint8
	}{
		{"turn then mirror", []byte{3, 4}, 2, 4, [][]uint8{{13, 3}, {12, 2}, {11, 1}, {10, 0}}},
		{"mirror then turn", []byte{4, 3}, 2, 4, [][]uint8{{0, 10}, {1, 11}, {2, 12}, {3, 13}}},
		{"aperture then turn", []byte{5, 3}, 2, 3, [][]uint8{{3, 13}, {2, 12}, {1, 11}}},
		{"no transform", nil, 4, 2, [][]uint8{{0, 1, 2, 3}, {10, 11, 12, 13}}},
	} {
		p, err := ReadPlacement(bytes.NewReader(placed(c.order...)))
		if err != nil {
			t.Fatalf("%s: ReadPlacement: %v", c.name, err)
		}
		if w, h, err := p.Size(4, 2); err != nil || w != c.w || h != c.h {
			t.Errorf("%s: Size = %dx%d, %v, want %dx%d", c.name, w, h, err, c.w, c.h)
		}
		src := image.NewRGBA(image.Rect(0, 0, 4, 2))
		for y := range 2 {
			for x := range 4 {
				src.SetRGBA(x, y, color.RGBA{R: uint8(10*y + x), A: 255})
			}
		}
		img, err := p.Apply(src)
		if err != nil {
			t.Fatalf("%s: Apply: %v", c.name, err)
		}
		shown, ok := img.(*image.RGBA)
		if !ok || shown.Bounds() != image.Rect(0, 0, c.w, c.h) {
			t.Fatalf("%s: Apply returned %T at %v, want *image.RGBA at %dx%d", c.name, img, img.Bounds(), c.w, c.h)
		}
		for y, row := range c.want {
			for x, want := range row {
				if got := shown.RGBAAt(x, y).R; got != want {
					t.Errorf("%s: pixel %d,%d is %d, want %d", c.name, x, y, got, want)
				}
			}
		}
	}
}

// TestPlacementNeedsAContainer verifies that a stream without a file type box or a meta box naming its primary item has no placement.
func TestPlacementNeedsAContainer(t *testing.T) {
	ftyp := box("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	for name, data := range map[string][]byte{
		"no file type":    placed(3)[len(ftyp):],
		"no meta":         ftyp,
		"no primary item": append(ftyp, full("meta", 0, full("pitm", 0, be16(7)), box("iprp", box("ipco")))...),
	} {
		if _, err := ReadPlacement(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: ReadPlacement succeeded, want error", name)
		}
	}
}
