package hatch

import (
	"fmt"
	"image"
	"math"

	"github.com/lotekrelay/icebath/v2/pkg/pet"
	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// Box represents a pixel rectangle [left, top, right, bottom) with exclusive right and bottom bounds.
type Box [4]int

// boxArea returns the pixel area of b.
func boxArea(b Box) int { return max(b[2]-b[0], 0) * max(b[3]-b[1], 0) }

// blank allocates a transparent w-by-h NRGBA image.
func blank(w, h int) *image.NRGBA { return image.NewNRGBA(image.Rect(0, 0, w, h)) }

// decode decodes PNG, WebP, GIF, JPEG, BMP, TIFF, ICO, AVIF or HEIC bytes into a fresh zero-origin NRGBA copy within pet.MaxPixels,
// through the guarded pictures reader, which checks the header before decoding and contains a decoder that panics on malformed input.
func decode(data []byte) (*image.NRGBA, error) {
	_, width, height, err := pictures.Probe(data)
	if err != nil {
		return nil, err
	}
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("image: invalid size %dx%d", width, height)
	}
	if int64(width)*int64(height) > pet.MaxPixels {
		return nil, fmt.Errorf("image: %dx%d is larger than the %d-pixel limit", width, height, pet.MaxPixels)
	}
	img, _, err := pictures.Read(data, pet.MaxPixels)
	if err != nil {
		return nil, err
	}
	return copyImage(pet.NRGBA(img)), nil
}

// pixOff returns the byte offset of pixel (x, y) in a zero-origin NRGBA image.
func pixOff(img *image.NRGBA, x, y int) int { return y*img.Stride + x*4 }

// size returns the width and height of img.
func size(img *image.NRGBA) (int, int) { return img.Rect.Dx(), img.Rect.Dy() }

// shiftForDiv255 approximates division by 255 matching Pillow's rounding.
func shiftForDiv255(a uint32) uint32 { return ((a >> 8) + a) >> 8 }

// alphaComposite blends src over dst at (dx, dy) in place using Pillow-compatible integer alpha compositing.
func alphaComposite(dst, src *image.NRGBA, dx, dy int) {
	dw, dh := size(dst)
	sw, sh := size(src)
	const precisionBits = 7
	for y := range sh {
		ty := y + dy
		if ty < 0 || ty >= dh {
			continue
		}
		for x := range sw {
			tx := x + dx
			if tx < 0 || tx >= dw {
				continue
			}
			s := src.Pix[pixOff(src, x, y):]
			d := dst.Pix[pixOff(dst, tx, ty):]
			sa := uint32(s[3])
			if sa == 0 {
				continue
			}
			blend := uint32(d[3]) * (255 - sa)
			outa255 := sa*255 + blend
			coef1 := sa * 255 * 255 * (1 << precisionBits) / outa255
			coef2 := 255*(1<<precisionBits) - coef1
			for c := range 3 {
				tmp := uint32(s[c])*coef1 + uint32(d[c])*coef2
				d[c] = uint8(shiftForDiv255(tmp+(0x80<<precisionBits)) >> precisionBits)
			}
			d[3] = uint8(shiftForDiv255(outa255 + 0x80))
		}
	}
}

// place composites sprite onto a new transparent w-by-h canvas at (ox, oy).
func place(sprite *image.NRGBA, w, h, ox, oy int) *image.NRGBA {
	canvas := blank(w, h)
	alphaComposite(canvas, sprite, ox, oy)
	return canvas
}

// crop extracts region b from img into a new image, leaving out-of-bounds pixels transparent.
func crop(img *image.NRGBA, b Box) *image.NRGBA {
	out := blank(b[2]-b[0], b[3]-b[1])
	w, h := size(img)
	for y := max(b[1], 0); y < min(b[3], h); y++ {
		x0, x1 := max(b[0], 0), min(b[2], w)
		if x1 <= x0 {
			continue
		}
		copy(out.Pix[pixOff(out, x0-b[0], y-b[1]):pixOff(out, x1-b[0], y-b[1])], img.Pix[pixOff(img, x0, y):pixOff(img, x1, y)])
	}
	return out
}

// clearRegion zeroes pixels inside the clamped intersection of b and img in place.
func clearRegion(img *image.NRGBA, b Box) {
	w, h := size(img)
	for y := max(0, b[1]); y < min(h, b[3]); y++ {
		for x := max(0, b[0]); x < min(w, b[2]); x++ {
			o := pixOff(img, x, y)
			img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3] = 0, 0, 0, 0
		}
	}
}

// getbbox returns the bounding box of non-zero alpha pixels, matching Pillow's Image.getbbox.
func getbbox(img *image.NRGBA) (Box, bool) {
	w, h := size(img)
	l, t, r, b := w, h, 0, 0
	found := false
	for y := range h {
		for x := range w {
			if img.Pix[pixOff(img, x, y)+3] != 0 {
				found = true
				l, t, r, b = min(l, x), min(t, y), max(r, x+1), max(b, y+1)
			}
		}
	}
	return Box{l, t, r, b}, found
}

// copyImage returns a deep copy of img.
func copyImage(img *image.NRGBA) *image.NRGBA {
	w, h := size(img)
	out := blank(w, h)
	for y := range h {
		copy(out.Pix[y*out.Stride:y*out.Stride+w*4], img.Pix[y*img.Stride:y*img.Stride+w*4])
	}
	return out
}

// pilCoord truncates v to an integer sample index, mapping negative values to -1 to match Pillow.
func pilCoord(v float64) int {
	if v < 0 {
		return -1
	}
	return int(v)
}

// resizeNearest resizes img to ow by oh using nearest-neighbor sampling aligned to Pillow pixel centers.
func resizeNearest(img *image.NRGBA, ow, oh int) *image.NRGBA {
	iw, ih := size(img)
	if ow == iw && oh == ih {
		return copyImage(img)
	}
	out := blank(ow, oh)
	ax, ay := float64(iw)/float64(ow), float64(ih)/float64(oh)
	xin := make([]int, ow)
	xo := ax * 0.5
	for x := range ow {
		xin[x] = pilCoord(xo)
		xo += ax
	}
	yo := ay * 0.5
	for y := range oh {
		yi := pilCoord(yo)
		yo += ay
		if yi < 0 || yi >= ih {
			continue
		}
		for x := range ow {
			if xin[x] < 0 || xin[x] >= iw {
				continue
			}
			copy(out.Pix[pixOff(out, x, y):pixOff(out, x, y)+4], img.Pix[pixOff(img, xin[x], yi):pixOff(img, xin[x], yi)+4])
		}
	}
	return out
}

// flipLeftRight returns a horizontally mirrored copy of img.
func flipLeftRight(img *image.NRGBA) *image.NRGBA {
	w, h := size(img)
	out := blank(w, h)
	for y := range h {
		for x := range w {
			copy(out.Pix[pixOff(out, w-1-x, y):pixOff(out, w-1-x, y)+4], img.Pix[pixOff(img, x, y):pixOff(img, x, y)+4])
		}
	}
	return out
}

// columnProfile computes per-column alpha averages via Pillow-compatible vertical bilinear resampling.
func columnProfile(img *image.NRGBA) []int {
	w, h := size(img)
	out := make([]int, w)
	if h == 1 {
		for x := range w {
			out[x] = int(img.Pix[pixOff(img, x, 0)+3])
		}
		return out
	}
	const precisionBits = 32 - 8 - 2
	scale := float64(h)
	support := scale
	center := 0.5 * scale
	ss := 1.0 / scale
	ymin := max(int(center-support+0.5), 0)
	ymax := min(int(center+support+0.5), h) - ymin
	weights := make([]float64, ymax)
	total := 0.0
	for y := range ymax {
		t := math.Abs((float64(y+ymin) - center + 0.5) * ss)
		wv := 0.0
		if t < 1.0 {
			wv = 1.0 - t
		}
		weights[y] = wv
		total += wv
	}
	kk := make([]int64, ymax)
	for y := range ymax {
		k := weights[y]
		if total != 0 {
			k /= total
		}
		if k < 0 {
			kk[y] = int64(-0.5 + k*float64(int64(1)<<precisionBits))
		} else {
			kk[y] = int64(0.5 + k*float64(int64(1)<<precisionBits))
		}
	}
	for x := range w {
		sum := int64(1) << (precisionBits - 1)
		for y := range ymax {
			sum += int64(img.Pix[pixOff(img, x, y+ymin)+3]) * kk[y]
		}
		switch {
		case sum >= int64(1)<<precisionBits<<8:
			out[x] = 255
		case sum <= 0:
			out[x] = 0
		default:
			out[x] = int(sum >> precisionBits)
		}
	}
	return out
}

// erodeAlpha3 applies a 3x3 minimum filter to the alpha channel in place, matching Pillow's MinFilter(3).
func erodeAlpha3(img *image.NRGBA) {
	w, h := size(img)
	src := make([]uint8, w*h)
	for y := range h {
		for x := range w {
			src[y*w+x] = img.Pix[pixOff(img, x, y)+3]
		}
	}
	clamp := func(v, hi int) int { return max(0, min(hi-1, v)) }
	for y := range h {
		for x := range w {
			m := uint8(255)
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					m = min(m, src[clamp(y+dy, h)*w+clamp(x+dx, w)])
				}
			}
			img.Pix[pixOff(img, x, y)+3] = m
		}
	}
}

// roundHalfEven rounds v to the nearest integer with ties to even, matching Python's round.
func roundHalfEven(v float64) int { return int(math.RoundToEven(v)) }

// floorDiv performs integer floor division matching Python's // operator.
func floorDiv(a, b int) int {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
