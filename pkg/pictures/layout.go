package pictures

import (
	"image"
	"image/color"
	"math"
)

// Fit scales (w, h) pixels to fit within cols by rows cells without upscaling.
func Fit(w, h, cols, rows, cw, ch int) (int, int) {
	cw, ch = max(cw, 1), max(ch, 1)
	f := math.Min(1, math.Min(float64(cols*cw)/float64(max(w, 1)), float64(rows*ch)/float64(max(h, 1))))
	c := int(math.Ceil(float64(w) * f / float64(cw)))
	r := int(math.Ceil(float64(h) * f / float64(ch)))
	return min(max(c, 1), cols), min(max(r, 1), rows)
}

// Canvas composites img onto a w by h RGBA buffer: transparent when opaque is false (kitty), blended over an opaque surface when it is
// true (sixel and iTerm2).
func Canvas(img *image.NRGBA, w, h int, opaque bool, surface color.RGBA) []byte {
	out := make([]byte, w*h*4)
	if opaque {
		for i := 0; i < len(out); i += 4 {
			out[i], out[i+1], out[i+2], out[i+3] = surface.R, surface.G, surface.B, 0xff
		}
	}
	iw, ih := min(img.Rect.Dx(), w), min(img.Rect.Dy(), h)
	for y := range ih {
		src := img.Pix[y*img.Stride : y*img.Stride+iw*4]
		dst := out[y*w*4 : y*w*4+iw*4]
		if !opaque {
			copy(dst, src)
			continue
		}
		for x := 0; x < iw*4; x += 4 {
			a := int(src[x+3])
			for k := range 3 {
				dst[x+k] = uint8((int(src[x+k])*a + int(dst[x+k])*(255-a) + 127) / 255)
			}
		}
	}
	return out
}
