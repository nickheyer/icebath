//go:build (!linux && !darwin && !windows) || nodynamic || arm || 386 || mips || mipsle || loong64 || (windows && arm64)

package heic

import (
	"errors"
	"image"
	"io"
)

// errDisabled reports that this build does not load libheif.
var errDisabled = errors.New("heic: dynamic disabled")

// bind reports that libheif is not available in this build.
func bind() error {
	return errDisabled
}

func decodeDynamic(r io.Reader, configOnly bool) (image.Image, image.Config, error) {
	return nil, image.Config{}, errDisabled
}

func decodeDynamicAll(data []byte) (*HEIC, error) {
	return nil, errDisabled
}

func decodeDynamicSequence(data []byte, info *seqInfo, want int) (*HEIC, error) {
	return nil, errDisabled
}

func loadLibrary() (uintptr, error) {
	return 0, errDisabled
}
