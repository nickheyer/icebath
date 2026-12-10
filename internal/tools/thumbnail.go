package tools

import (
	"bytes"
	"encoding/base64"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"os"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// Maximum thumbnail edge length in pixels (2x cell grid for retina sharpness).
	thumbnailSide = 128
	// Upper limits on input image size and pixel count to avoid excessive memory use.
	thumbnailBytes  = 40 << 20
	thumbnailPixels = 100_000_000
)

// Thumbnail scales an encoded image down to at most thumbnailSide pixels per side, returning JPEG (opaque) or PNG bytes and MIME type.
// Returns nil, "" if the image cannot be decoded or exceeds size limits.
func Thumbnail(data []byte) ([]byte, string) {
	if len(data) == 0 || len(data) > thumbnailBytes {
		return nil, ""
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width*config.Height > thumbnailPixels {
		return nil, ""
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, ""
	}
	w, h := config.Width, config.Height
	if w > thumbnailSide || h > thumbnailSide {
		if w >= h {
			w, h = thumbnailSide, max(h*thumbnailSide/w, 1)
		} else {
			w, h = max(w*thumbnailSide/h, 1), thumbnailSide
		}
	}
	small := image.NewNRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(small, small.Bounds(), img, img.Bounds(), draw.Src, nil)
	var out bytes.Buffer
	mime := "image/png"
	if small.Opaque() {
		mime = "image/jpeg"
		err = jpeg.Encode(&out, small, &jpeg.Options{Quality: 85})
	} else {
		err = png.Encode(&out, small)
	}
	if err != nil {
		return nil, ""
	}
	return out.Bytes(), mime
}

// ThumbnailFile reads an image file and returns a base64 data URL thumbnail for UI display, or "" on error.
func ThumbnailFile(file string) string {
	if !fsx.IsFile(file) {
		return ""
	}
	if info, err := os.Stat(file); err != nil || info.Size() > thumbnailBytes {
		return ""
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	small, mime := Thumbnail(data)
	if small == nil {
		return ""
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(small)
}
