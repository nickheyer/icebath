package pet

import (
	"image"

	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// ReadLook decodes a picture of a pet, such as a hatch's candidate look, through the guarded pictures reader, which refuses one past
// MaxPixels from its header before decoding it. It returns the picture and its opaque box, which is empty when the picture is blank.
func ReadLook(data []byte) (*image.NRGBA, image.Rectangle, error) {
	decoded, _, err := pictures.Read(data, MaxPixels)
	if err != nil {
		return nil, image.Rectangle{}, err
	}
	img := NRGBA(decoded)
	return img, Opaque(img), nil
}
