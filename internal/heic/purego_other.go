//go:build (!linux && !darwin && !windows) || nodynamic || arm || 386 || mips || mipsle || loong64 || (windows && arm64)

package heic

import (
	"fmt"
	"image"
	"io"
)

var (
	dynamic    = false
	dynamicErr = fmt.Errorf("heic: dynamic disabled")
)

func decodeDynamic(r io.Reader, configOnly bool) (image.Image, image.Config, error) {
	return nil, image.Config{}, dynamicErr
}

func decodeDynamicAll(data []byte) (*HEIC, error) {
	return nil, dynamicErr
}

func decodeDynamicSequence(data []byte, info *seqInfo, want int) (*HEIC, error) {
	return nil, dynamicErr
}

func loadLibrary() (uintptr, error) {
	return 0, dynamicErr
}
