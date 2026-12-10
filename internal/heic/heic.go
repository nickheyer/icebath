//go:build !android

// Package heic decodes HEIC images and registers the format with package image on import.
//
// On non-Android platforms this delegates to github.com/gen2brain/heic. Because gen2brain/heic fails to compile on Android arm64/amd64
// (decode_dynamic*.go conflicts with purego_other.go), the WASM-based Android files are vendored locally as *_android.go until upstream
// builds cleanly on Android.
package heic

import (
	"image"
	"io"

	library "github.com/gen2brain/heic"
)

// Decode reads a HEIC image, returning the first frame for image sequences.
func Decode(r io.Reader) (image.Image, error) {
	return library.Decode(r)
}

// DecodeConfig reads the color model and dimensions of a HEIC image without decoding pixels.
func DecodeConfig(r io.Reader) (image.Config, error) {
	return library.DecodeConfig(r)
}
