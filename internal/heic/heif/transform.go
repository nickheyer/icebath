package heif

import "image"

// raw is an image's samples as the transforms move them: whole pixels of psize bytes, straight or premultiplied alpha.
type raw struct {
	pix    []byte
	stride int
	w, h   int
	psize  int
	// premultiplied reports that the samples carry premultiplied alpha, as image.RGBA and image.RGBA64 do, so toImage returns that type
	premultiplied bool
}

func toRaw(img image.Image) (*raw, bool) {
	switch m := img.(type) {
	case *image.NRGBA:
		return &raw{pix: m.Pix, stride: m.Stride, w: m.Rect.Dx(), h: m.Rect.Dy(), psize: 4}, true
	case *image.NRGBA64:
		return &raw{pix: m.Pix, stride: m.Stride, w: m.Rect.Dx(), h: m.Rect.Dy(), psize: 8}, true
	case *image.RGBA:
		return &raw{pix: m.Pix, stride: m.Stride, w: m.Rect.Dx(), h: m.Rect.Dy(), psize: 4, premultiplied: true}, true
	case *image.RGBA64:
		return &raw{pix: m.Pix, stride: m.Stride, w: m.Rect.Dx(), h: m.Rect.Dy(), psize: 8, premultiplied: true}, true
	}

	return nil, false
}

func (r *raw) toImage() image.Image {
	rect := image.Rect(0, 0, r.w, r.h)
	switch {
	case r.psize == 4 && r.premultiplied:
		return &image.RGBA{Pix: r.pix, Stride: r.stride, Rect: rect}
	case r.psize == 4:
		return &image.NRGBA{Pix: r.pix, Stride: r.stride, Rect: rect}
	case r.premultiplied:
		return &image.RGBA64{Pix: r.pix, Stride: r.stride, Rect: rect}
	}

	return &image.NRGBA64{Pix: r.pix, Stride: r.stride, Rect: rect}
}

func (r *raw) alloc(w, h int) *raw {
	return &raw{pix: make([]byte, w*h*r.psize), stride: w * r.psize, w: w, h: h, psize: r.psize, premultiplied: r.premultiplied}
}

func (r *raw) at(x, y int) []byte {
	o := y*r.stride + x*r.psize

	return r.pix[o : o+r.psize]
}

func (r *raw) crop(x, y, w, h int) *raw {
	out := r.alloc(w, h)
	for j := range h {
		copy(out.pix[j*out.stride:][:w*r.psize], r.at(x, y+j)[:w*r.psize])
	}

	return out
}

// rotate turns the image anti-clockwise by angle quarter turns.
func (r *raw) rotate(angle int) *raw {
	if angle == 0 {
		return r
	}
	w, h := r.w, r.h
	if angle&1 != 0 {
		w, h = h, w
	}
	out := r.alloc(w, h)

	for j := range r.h {
		for i := range r.w {
			var dx, dy int
			switch angle {
			case 1:
				dx, dy = j, r.w-1-i
			case 2:
				dx, dy = r.w-1-i, r.h-1-j
			default:
				dx, dy = r.h-1-j, i
			}
			copy(out.at(dx, dy), r.at(i, j))
		}
	}

	return out
}

func (r *raw) mirror(axis int) *raw {
	if axis == 0 {
		for y := range r.h / 2 {
			a := r.pix[y*r.stride:][:r.w*r.psize]
			b := r.pix[(r.h-1-y)*r.stride:][:r.w*r.psize]
			for i := range a {
				a[i], b[i] = b[i], a[i]
			}
		}

		return r
	}

	for y := range r.h {
		for x := range r.w / 2 {
			a, b := r.at(x, y), r.at(r.w-1-x, y)
			for i := range a {
				a[i], b[i] = b[i], a[i]
			}
		}
	}

	return r
}

// cropRect derives the clean aperture rectangle, in fractions throughout.
func cropRect(clap *[8]uint32, w, h int) (int, int, int, int, bool) {
	widthN, widthD := int64(int32(clap[0])), int64(int32(clap[1]))
	heightN, heightD := int64(int32(clap[2])), int64(int32(clap[3]))
	horizN, horizD := int64(int32(clap[4])), int64(int32(clap[5]))
	vertN, vertD := int64(int32(clap[6])), int64(int32(clap[7]))

	if widthD <= 0 || heightD <= 0 || horizD <= 0 || vertD <= 0 ||
		widthN < 0 || heightN < 0 {
		return 0, 0, 0, 0, false
	}
	if widthN%widthD != 0 || heightN%heightD != 0 {
		return 0, 0, 0, 0, false
	}
	clapW, clapH := widthN/widthD, heightN/heightD

	numX := int64(w)*horizD + 2*horizN - clapW*horizD
	denX := 2 * horizD
	numY := int64(h)*vertD + 2*vertN - clapH*vertD
	denY := 2 * vertD
	if numX%denX != 0 || numY%denY != 0 {
		return 0, 0, 0, 0, false
	}
	x, y := numX/denX, numY/denY

	if x < 0 || y < 0 || clapW <= 0 || clapH <= 0 ||
		x+clapW > int64(w) || y+clapH > int64(h) {
		return 0, 0, 0, 0, false
	}

	return int(x), int(y), int(clapW), int(clapH), true
}

// transforms lists the item's transformative properties, clap, irot and imir, in the order its ipma entry associates them. ISO/IEC
// 23008-12 6.5.1 applies them in that order, and so does libheif. MIAF 7.3.6.7 has a file list them as clap, irot, imir, but a
// file that lists them otherwise is still read the way it says.
func (f *file) transforms(it *item) []*property {
	var out []*property

	for _, ip := range it.props {
		if p := f.meta.propAt(ip); p != nil && (p.typ == "clap" || p.typ == "irot" || p.typ == "imir") {
			out = append(out, p)
		}
	}

	return out
}

// leading is the item's clean aperture when it is the first transform the item lists, the only one clip may apply to the decoded
// planes before any rotation or mirror.
func (f *file) leading(it *item) *property {
	if ts := f.transforms(it); len(ts) > 0 && ts[0].typ == "clap" {
		return ts[0]
	}

	return nil
}

// transform applies the item's transforms in the order it lists them, skipping the leading aperture when clip already applied it.
func (f *file) transform(it *item, img image.Image, clapped bool) (image.Image, error) {
	ts := f.transforms(it)
	if clapped {
		ts = ts[1:]
	}

	if len(ts) == 0 {
		return img, nil
	}

	if aliasesPicture(img) {
		return nil, ErrUnsupported
	}

	r, ok := toRaw(img)
	if !ok {
		return nil, ErrUnsupported
	}

	for _, p := range ts {
		switch p.typ {
		case "clap":
			x, y, w, h, ok := cropRect(&p.clap, r.w, r.h)
			if !ok {
				return nil, ErrInvalid
			}

			if x != 0 || y != 0 || w != r.w || h != r.h {
				r = r.crop(x, y, w, h)
			}
		case "irot":
			r = r.rotate(int(p.angle))
		case "imir":
			r = r.mirror(int(p.axis))
		}
	}

	return r.toImage(), nil
}

// transformed is the size transform turns a w by h image of the item into: an aperture crops it, a quarter turn swaps its sides
// and a mirror keeps them. clapped skips the leading aperture, as transform does.
func (f *file) transformed(it *item, w, h int, clapped bool) (int, int, error) {
	ts := f.transforms(it)
	if clapped {
		ts = ts[1:]
	}

	for _, p := range ts {
		switch p.typ {
		case "clap":
			_, _, cw, ch, ok := cropRect(&p.clap, w, h)
			if !ok {
				return 0, 0, ErrInvalid
			}

			w, h = cw, ch
		case "irot":
			if p.angle&1 != 0 {
				w, h = h, w
			}
		}
	}

	return w, h, nil
}
