// Package heic decodes HEIC images and image sequences and registers the format with package image on import.
//
// When libheif is available on supported targets (linux, android, darwin, and windows/amd64, excluding 32-bit, mips,
// loong64, windows/arm64, and nodynamic builds), it loads the shared library via purego. Otherwise, or when libheif
// rejects an input, it uses the pure-Go HEVC decoder and HEIF container reader in the hevc and heif subpackages
// (copied from github.com/gen2brain/h265 under its MIT license). The libheif binding and ISOBMFF, sequence, and Exif
// parsers are copied from github.com/gen2brain/heic (see LICENSE) with bounds checks on container counts and lengths.
//
// Decode returns the primary image, or the first sequence frame when no primary image is present, matching
// DecodeConfig. Decoded images larger than the header dimensions are rejected. Both decoders apply clean aperture,
// rotation, and mirror transforms so DecodeConfig and Decode report the display orientation.
package heic

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
)

// ErrDecode is returned when the input cannot be decoded as a HEIC image.
var ErrDecode = errors.New("heic: decode failed")

// Decode reads a HEIC image from r, returning the primary image or the first sequence frame.
// It rejects any decoded image larger than the dimensions reported by DecodeConfig.
func Decode(r io.Reader) (image.Image, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("heic: read: %w", err)
	}

	// Match DecodeConfig's size limit from the header prefix, falling back to the full buffer if the header is past it.
	cfg, err := config(data[:min(len(data), heifMaxHeaderSize)])
	if err != nil && len(data) > heifMaxHeaderSize {
		cfg, err = config(data)
	}
	if err != nil {
		return nil, err
	}

	// Fall back to the pure-Go decoder when libheif fails (for example, unrecognized brands or missing HEVC support).
	var img image.Image
	if !ForceGoMode && bind() == nil {
		img, err = decodeDynamicFirst(data)
		if err != nil {
			img, err = decodePure(data)
		}
	} else {
		img, err = decodePure(data)
	}
	if err != nil {
		return nil, err
	}

	if b := img.Bounds(); b.Dx() > cfg.Width || b.Dy() > cfg.Height {
		return nil, fmt.Errorf("%w: image decodes at %dx%d, larger than declared %dx%d", ErrDecode, b.Dx(), b.Dy(), cfg.Width, cfg.Height)
	}

	return img, nil
}

// decodeDynamicFirst decodes the primary image with libheif, or the first sequence frame when the file has no primary image.
func decodeDynamicFirst(data []byte) (image.Image, error) {
	img, _, err := decodeDynamic(bytes.NewReader(data), false)
	if err == nil {
		return img, nil
	}

	info, ok := parseSequence(data)
	if !ok {
		return nil, err
	}

	h, err := decodeDynamicSequence(data, info, 1)
	if err != nil {
		return nil, err
	}

	return h.Image[0], nil
}

// HEIC stores decoded sequence frames and their per-frame delays in seconds.
type HEIC struct {
	Image []image.Image
	Delay []float64
}

// DecodeAll reads a HEIC image sequence from r and returns all frames. A still image yields one frame.
func DecodeAll(r io.Reader) (*HEIC, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("heic: read: %w", err)
	}

	if !ForceGoMode && bind() == nil {
		if h, err := decodeDynamicAll(data); err == nil {
			return h, nil
		}
	}

	return decodePureAll(data)
}

// DecodeConfig returns the color model and image dimensions from the first heifMaxHeaderSize bytes
// without decoding any pixels.
func DecodeConfig(r io.Reader) (image.Config, error) {
	data, err := io.ReadAll(io.LimitReader(r, heifMaxHeaderSize))
	if err != nil {
		return image.Config{}, fmt.Errorf("heic: read: %w", err)
	}

	return config(data)
}

// config returns the image dimensions and color model from header bytes, using libheif when loaded
// and falling back to sequence metadata or the pure-Go decoder.
func config(data []byte) (image.Config, error) {
	if ForceGoMode || bind() != nil {
		return pureConfig(data)
	}

	if _, cfg, err := decodeDynamic(bytes.NewReader(data), true); err == nil {
		return cfg, nil
	}

	if info, ok := parseSequence(data); ok {
		return image.Config{ColorModel: color.NRGBAModel, Width: info.width, Height: info.height}, nil
	}

	return pureConfig(data)
}

// ForceGoMode forces the pure-Go decoder even when libheif is loaded.
// It is not safe to modify concurrently with decoding.
var ForceGoMode bool

// Dynamic returns the error, if any, from opening the libheif shared library, which the first call to it or to a decode function opens.
func Dynamic() error {
	return bind()
}

const (
	heifMaxHeaderSize = 262144

	heifColorspaceUndefined  = 99
	heifColorspaceYCbCr      = 0
	heifColorspaceRGB        = 1
	heifColorspaceMonochrome = 2

	heifChannelY           = 0
	heifChannelCb          = 1
	heifChannelCr          = 2
	heifChannelR           = 3
	heifChannelG           = 4
	heifChannelB           = 5
	heifChannelAlpha       = 6
	heifChannelInterleaved = 10

	heifChromaUndefined       = 99
	heifChromaMonochrome      = 0
	heifChroma420             = 1
	heifChroma422             = 2
	heifChroma444             = 3
	heifChromaInterleavedRGBA = 11

	heifFiletypeYesSupported = 1
)

func yCbCrSize(r image.Rectangle, subsampleRatio image.YCbCrSubsampleRatio) (w, h, cw, ch int) {
	w, h = r.Dx(), r.Dy()

	switch subsampleRatio {
	case image.YCbCrSubsampleRatio422:
		cw = (r.Max.X+1)/2 - r.Min.X/2
		ch = h
	case image.YCbCrSubsampleRatio420:
		cw = (r.Max.X+1)/2 - r.Min.X/2
		ch = (r.Max.Y+1)/2 - r.Min.Y/2
	default:
		cw = w
		ch = h
	}

	return
}

func init() {
	for _, brand := range []string{"heic", "heix", "heim", "heis", "hevc", "hevx", "hevm", "hevs", "msf1"} {
		image.RegisterFormat("heic", "????ftyp"+brand, Decode, DecodeConfig)
	}
}
