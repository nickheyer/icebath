package heic

import (
	"bytes"
	"fmt"
	"image"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/heic/heif"
)

// maxFramePixels caps the coded frame size allocated by the Go decoder. It matches images.MaxPixels
// without creating an import cycle between internal/images and internal/heic.
const maxFramePixels = 2 * 89478485

// pureOptions configures the pure-Go decoder with frame-size and frame-count limits and automatic
// clean aperture, rotation, and mirror transforms to match libheif.
var pureOptions = heif.Options{AutoRotate: true, FrameSizeLimit: maxFramePixels, MaxFrames: maxSeqSamples}

// errMalformed is returned when a panic inside the pure-Go decoder is recovered, built on first use and the same error every time.
var errMalformed = sync.OnceValue(func() error { return fmt.Errorf("%w: HEVC decoder failed on malformed input", ErrDecode) })

// contained recovers panics on the current goroutine and converts them into errMalformed.
func contained(err *error) {
	if recover() != nil {
		*err = errMalformed()
	}
}

// pureConfig reads image metadata for the primary image or sequence track using the pure-Go decoder.
func pureConfig(data []byte) (cfg image.Config, err error) {
	defer contained(&err)

	cfg, err = heif.DecodeConfig(bytes.NewReader(data), pureOptions)
	if err != nil {
		return image.Config{}, fmt.Errorf("%w: %w", ErrDecode, err)
	}

	return cfg, nil
}

// decodePure decodes the primary image, or the first sequence frame when no primary image is present.
func decodePure(data []byte) (img image.Image, err error) {
	defer contained(&err)

	img, err = heif.Decode(bytes.NewReader(data), pureOptions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDecode, err)
	}

	return img, nil
}

// decodePureAll decodes all sequence frames, or returns the primary image as a single-frame sequence.
func decodePureAll(data []byte) (h *HEIC, err error) {
	defer contained(&err)

	all, err := heif.DecodeAll(bytes.NewReader(data), pureOptions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDecode, err)
	}

	return &HEIC{Image: all.Image, Delay: all.Delay}, nil
}
