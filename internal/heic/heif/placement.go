package heif

import (
	"errors"
	"image"
	"io"
)

// Placement describes the clean aperture, rotation, and mirror transforms for a HEIF container's
// primary image item (HEIC or AVIF), applied in the order listed by its ipma entry.
type Placement struct {
	f  *file
	it *item
}

// ReadPlacement reads the primary item's placement from the meta box without reading past it.
// It works regardless of the item's codec (for example, AV1 in AVIF).
func ReadPlacement(r io.Reader) (*Placement, error) {
	f := &file{}
	seen := false
	err := eachBoxReader(r, func(typ string, n int64, body io.Reader) error {
		switch typ {
		case "ftyp":
			seen = true
		case "meta":
			b, err := boxBytes(body, n)
			if err != nil {
				return err
			}

			m, err := parseMeta(b)
			if err != nil {
				return err
			}

			f.meta = m

			return errStop
		}

		return nil
	})
	if err != nil && !errors.Is(err, errStop) {
		return nil, err
	}

	if !seen || f.meta == nil {
		return nil, ErrInvalid
	}

	it := f.meta.items[f.meta.primary]
	if it == nil {
		return nil, ErrInvalid
	}

	return &Placement{f: f, it: it}, nil
}

// Size returns the size the placement turns a w by h image of the item into: an aperture crops it, a quarter turn swaps its sides and a
// mirror keeps them. An aperture that does not fit a w by h image is ErrInvalid.
func (p *Placement) Size(w, h int) (int, int, error) {
	return p.f.transformed(p.it, w, h, false)
}

// Apply transforms img (decoded at its coded dimensions) into its displayed orientation and crop.
// img must be *image.NRGBA, *image.NRGBA64, *image.RGBA, or *image.RGBA64, and Apply returns the same type.
// Any other type returns ErrUnsupported when the item lists a transform. Transforms may reuse img's pixels.
func (p *Placement) Apply(img image.Image) (image.Image, error) {
	return p.f.transform(p.it, img, false)
}
