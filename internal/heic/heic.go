//go:build !android

// Package heic reads HEIC images, and registers the format with package image as it is imported.
//
// Everywhere but on Android it is github.com/gen2brain/heic. That library does not compile for Android on arm64 and amd64, at v0.7.2 and
// on its main branch alike: decode_dynamic.go and decode_dynamic_other.go, which read through libheif, are built for android beside
// purego_other.go, the stand-in of a build with no libheif, and the two declare the same names. The library means Android to be built
// with the stand-in, as purego_unix.go, its loader of libheif, leaves android out. So on Android this package is the library's own
// files of that build, copied here under the names *_android.go, each as the library has it but for its //go:build and //go:generate
// lines: its decoder compiled to WebAssembly, which the library reads with wherever no libheif is installed. LICENSE is the library's,
// for those files and for lib. The test of this package holds the copies to the version of the library go.mod requires, and says when
// the library builds for Android by itself, which is when the copies go and this package is the library everywhere
package heic

import (
	"image"
	"io"

	library "github.com/gen2brain/heic"
)

// Reads a HEIC image, the first frame of one that holds a sequence
func Decode(r io.Reader) (image.Image, error) {
	return library.Decode(r)
}

// Reads the color model and the size of a HEIC image without reading its pixels
func DecodeConfig(r io.Reader) (image.Config, error) {
	return library.DecodeConfig(r)
}
