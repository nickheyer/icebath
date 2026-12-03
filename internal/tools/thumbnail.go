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
	// Longest side of the picture the window shows of a result, twice the cells it draws it on at most so it stays sharp
	thumbnailSide = 128
	// Largest picture a thumbnail is made from, in bytes and in pixels
	thumbnailBytes  = 40 << 20
	thumbnailPixels = 100_000_000
)

// Small copy of a picture a tool made or looked at, which the window draws with the call's result, as JPEG or PNG bytes and their type; nil
// when it can't be read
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

// Thumbnail of the picture in a file as a data URL, which a call's Display carries for its view to draw; empty when it is no picture that
// can be read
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
