package pet

import (
	"image"
	"math"

	"golang.org/x/image/draw"
)

// Scaled returns the pixels across and down that a pet takes at the scale when its frames fill the box, at least one each way.
func Scaled(box image.Rectangle, scale float64) (w, h int) {
	scale = Clamp(scale)
	return max(int(math.Round(float64(box.Dx())*scale)), 1), max(int(math.Round(float64(box.Dy())*scale)), 1)
}

// Fit returns each frame cut to the box and scaled into w by h pixels with its proportions kept and set in the middle, each a new
// picture. Every frame in a sheet is cut to the same box, so the pet never slides or swells from one frame or state to the next. A pet
// made larger keeps the sharp pixels of its sheet, and one made smaller is smoothed.
func Fit(frames []*image.NRGBA, box image.Rectangle, w, h int) []*image.NRGBA {
	w, h = max(w, 1), max(h, 1)
	bw, bh := max(box.Dx(), 1), max(box.Dy(), 1)
	f := math.Min(float64(w)/float64(bw), float64(h)/float64(bh))
	sw := min(max(int(math.Round(float64(bw)*f)), 1), w)
	sh := min(max(int(math.Round(float64(bh)*f)), 1), h)
	at := image.Rect((w-sw)/2, (h-sh)/2, (w-sw)/2+sw, (h-sh)/2+sh)
	var scaler draw.Scaler = draw.CatmullRom
	if f > 1 {
		scaler = draw.NearestNeighbor
	}
	out := make([]*image.NRGBA, len(frames))
	for i, frame := range frames {
		src := frame.SubImage(box.Add(frame.Rect.Min))
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		scaler.Scale(dst, at, src, src.Bounds(), draw.Src, nil)
		out[i] = dst
	}
	return out
}
