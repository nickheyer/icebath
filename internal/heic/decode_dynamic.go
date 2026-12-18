//go:build (linux || darwin || windows) && !(nodynamic || arm || 386 || mips || mipsle || loong64 || (windows && arm64))

package heic

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"io"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	fourccPict             = 0x70696374
	heifErrorEndOfSequence = 13
)

func decodeDynamic(r io.Reader, configOnly bool) (image.Image, image.Config, error) {
	var err error
	var cfg image.Config
	var data []byte

	if configOnly {
		data, err = io.ReadAll(io.LimitReader(r, heifMaxHeaderSize))
		if err != nil {
			return nil, cfg, fmt.Errorf("read: %w", err)
		}
	} else {
		data, err = io.ReadAll(r)
		if err != nil {
			return nil, cfg, fmt.Errorf("read: %w", err)
		}
	}

	// heifCheckFiletype takes a pointer to data[0], so reject empty input.
	if len(data) == 0 {
		return nil, cfg, ErrDecode
	}

	check := heifCheckFiletype(data)
	if check != heifFiletypeYesSupported {
		return nil, cfg, ErrDecode
	}

	ctx := heifContextAlloc()
	defer heifContextFree(ctx)

	var e heifError

	e = heifContextReadFromMemoryWithoutCopy(ctx, data)
	if e.Code != 0 {
		return nil, cfg, ErrDecode
	}

	handle := new(heifImageHandle)

	e = heifContextGetPrimaryImageHandle(ctx, &handle)
	if e.Code != 0 {
		return nil, cfg, ErrDecode
	}
	defer heifImageHandleRelease(handle)

	cfg.Width = heifImageHandleGetWidth(handle)
	cfg.Height = heifImageHandleGetHeight(handle)

	isPremultiplied := heifImageHandleIsPremultipliedAlpha(handle)

	var colorspace, chroma int
	if versionMajor == 1 && versionMinor >= 17 {
		e = heifImageHandleGetPreferredDecodingColorspace(handle, &colorspace, &chroma)
		if e.Code != 0 {
			return nil, cfg, ErrDecode
		}

		if colorspace == heifColorspaceUndefined || chroma == heifChromaUndefined {
			colorspace = heifColorspaceYCbCr
			chroma = heifChroma420
			cfg.ColorModel = color.YCbCrModel
		}
		if colorspace == heifColorspaceRGB {
			chroma = heifChromaInterleavedRGBA
			if isPremultiplied {
				cfg.ColorModel = color.RGBAModel
			} else {
				cfg.ColorModel = color.NRGBAModel
			}
		}
	} else {
		colorspace = heifColorspaceYCbCr
		chroma = heifChroma420
		cfg.ColorModel = color.YCbCrModel
	}

	// Set the color model for YCbCr and monochrome, since the branch above only sets it for RGB or undefined.
	switch colorspace {
	case heifColorspaceYCbCr:
		cfg.ColorModel = color.YCbCrModel
	case heifColorspaceMonochrome:
		cfg.ColorModel = color.GrayModel
	}

	if configOnly {
		return nil, cfg, nil
	}

	options := heifDecodingOptionsAlloc()
	options.ConvertHdrTo8bit = 1
	defer heifDecodingOptionsFree(options)

	heifImg := new(heifImage)

	e = heifDecodeImage(handle, &heifImg, colorspace, chroma, options)
	if e.Code != 0 {
		return nil, cfg, ErrDecode
	}
	defer heifImageRelease(heifImg)

	var img image.Image
	rect := image.Rect(0, 0, cfg.Width, cfg.Height)

	switch colorspace {
	case heifColorspaceYCbCr:
		var subsampleRatio image.YCbCrSubsampleRatio
		switch chroma {
		case heifChroma420:
			subsampleRatio = image.YCbCrSubsampleRatio420
		case heifChroma422:
			subsampleRatio = image.YCbCrSubsampleRatio422
		case heifChroma444:
			subsampleRatio = image.YCbCrSubsampleRatio444
		}

		var yStride, uStride int
		y := heifImageGetPlaneReadonly(heifImg, heifChannelY, &yStride)
		cb := heifImageGetPlaneReadonly(heifImg, heifChannelCb, &uStride)
		cr := heifImageGetPlaneReadonly(heifImg, heifChannelCr, &uStride)

		_, _, _, ch := yCbCrSize(rect, subsampleRatio)
		i0 := yStride * cfg.Height
		i1 := yStride*cfg.Height + 1*uStride*ch
		i2 := yStride*cfg.Height + 2*uStride*ch
		b := make([]byte, i2)

		i := &image.YCbCr{
			Y:              b[:i0:i0],
			Cb:             b[i0:i1:i1],
			Cr:             b[i1:i2:i2],
			SubsampleRatio: subsampleRatio,
			YStride:        yStride,
			CStride:        uStride,
			Rect:           rect,
		}

		copy(i.Y, unsafe.Slice(y, yStride*cfg.Height))
		copy(i.Cb, unsafe.Slice(cb, uStride*ch))
		copy(i.Cr, unsafe.Slice(cr, uStride*ch))

		img = i
	case heifColorspaceMonochrome:
		var stride int
		grayData := heifImageGetPlaneReadonly(heifImg, heifChannelY, &stride)
		size := cfg.Height * stride

		i := &image.Gray{
			Pix:    make([]uint8, size),
			Stride: stride,
			Rect:   rect,
		}

		copy(i.Pix, unsafe.Slice(grayData, size))
		img = i
	case heifColorspaceRGB:
		var stride int
		rgbaData := heifImageGetPlaneReadonly(heifImg, heifChannelInterleaved, &stride)
		size := cfg.Height * stride

		if isPremultiplied {
			i := &image.RGBA{
				Pix:    make([]uint8, size),
				Stride: stride,
				Rect:   rect,
			}

			copy(i.Pix, unsafe.Slice(rgbaData, size))
			img = i
		} else {
			i := &image.NRGBA{
				Pix:    make([]uint8, size),
				Stride: stride,
				Rect:   rect,
			}

			copy(i.Pix, unsafe.Slice(rgbaData, size))
			img = i
		}
	default:
		return nil, cfg, fmt.Errorf("unsupported colorspace %d", colorspace)
	}

	runtime.KeepAlive(data)

	return img, cfg, nil
}

// bind opens libheif and binds its functions the first time a decode, DecodeConfig, or Dynamic needs it, and returns the error from
// opening it, or nil when it is loaded, on every call. A panic while binding, which a library missing a function causes, is that error.
var bind = sync.OnceValue(func() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()

	if libheif, err = loadLibrary(); err != nil {
		return err
	}

	purego.RegisterLibFunc(&_heifGetVersionNumberMajor, libheif, "heif_get_version_number_major")
	purego.RegisterLibFunc(&_heifGetVersionNumberMinor, libheif, "heif_get_version_number_minor")

	versionMajor = heifGetVersionNumberMajor()
	versionMinor = heifGetVersionNumberMinor()

	if versionMajor == 1 && versionMinor >= 17 {
		purego.RegisterLibFunc(&_heifImageHandleGetPreferredDecodingColorspace, libheif, "heif_image_handle_get_preferred_decoding_colorspace")
	}

	purego.RegisterLibFunc(&_heifCheckFiletype, libheif, "heif_check_filetype")
	purego.RegisterLibFunc(&_heifContextAlloc, libheif, "heif_context_alloc")
	purego.RegisterLibFunc(&_heifContextFree, libheif, "heif_context_free")
	purego.RegisterLibFunc(&_heifContextReadFromMemoryWithoutCopy, libheif, "heif_context_read_from_memory_without_copy")
	purego.RegisterLibFunc(&_heifContextGetPrimaryImageHandle, libheif, "heif_context_get_primary_image_handle")
	purego.RegisterLibFunc(&_heifImageHandleGetWidth, libheif, "heif_image_handle_get_width")
	purego.RegisterLibFunc(&_heifImageHandleGetHeight, libheif, "heif_image_handle_get_height")
	purego.RegisterLibFunc(&_heifImageHandleIsPremultipliedAlpha, libheif, "heif_image_handle_is_premultiplied_alpha")
	purego.RegisterLibFunc(&_heifImageHandleRelease, libheif, "heif_image_handle_release")
	purego.RegisterLibFunc(&_heifDecodingOptionsAlloc, libheif, "heif_decoding_options_alloc")
	purego.RegisterLibFunc(&_heifDecodingOptionsFree, libheif, "heif_decoding_options_free")
	purego.RegisterLibFunc(&_heifDecodeImage, libheif, "heif_decode_image")
	purego.RegisterLibFunc(&_heifImageGetPlaneReadonly, libheif, "heif_image_get_plane_readonly")
	purego.RegisterLibFunc(&_heifImageRelease, libheif, "heif_image_release")

	if versionMajor == 1 && versionMinor >= 19 {
		registerSequence()
	}

	return nil
})

func registerSequence() {
	defer func() {
		if recover() != nil {
			hasSequence = false
		}
	}()

	purego.RegisterLibFunc(&_heifContextNumberOfSequenceTracks, libheif, "heif_context_number_of_sequence_tracks")
	purego.RegisterLibFunc(&_heifContextGetTrackIds, libheif, "heif_context_get_track_ids")
	purego.RegisterLibFunc(&_heifContextGetTrack, libheif, "heif_context_get_track")
	purego.RegisterLibFunc(&_heifTrackGetTrackHandlerType, libheif, "heif_track_get_track_handler_type")
	purego.RegisterLibFunc(&_heifTrackGetTimescale, libheif, "heif_track_get_timescale")
	purego.RegisterLibFunc(&_heifTrackRelease, libheif, "heif_track_release")
	purego.RegisterLibFunc(&_heifTrackDecodeNextImage, libheif, "heif_track_decode_next_image")
	purego.RegisterLibFunc(&_heifImageGetDuration, libheif, "heif_image_get_duration")
	purego.RegisterLibFunc(&_heifImageGetPrimaryWidth, libheif, "heif_image_get_primary_width")
	purego.RegisterLibFunc(&_heifImageGetPrimaryHeight, libheif, "heif_image_get_primary_height")

	hasSequence = true
}

var (
	libheif uintptr

	hasSequence bool

	versionMajor int
	versionMinor int
)

var (
	_heifGetVersionNumberMajor           func() uint32
	_heifGetVersionNumberMinor           func() uint32
	_heifCheckFiletype                   func(*uint8, uint64) int
	_heifContextAlloc                    func() *heifContext
	_heifContextFree                     func(*heifContext)
	_heifImageHandleGetWidth             func(*heifImageHandle) int
	_heifImageHandleGetHeight            func(*heifImageHandle) int
	_heifImageHandleIsPremultipliedAlpha func(*heifImageHandle) int
	_heifImageHandleRelease              func(*heifImageHandle)
	_heifDecodingOptionsAlloc            func() *heifDecodingOptions
	_heifDecodingOptionsFree             func(*heifDecodingOptions)
	_heifImageGetPlaneReadonly           func(*heifImage, int, *int) *uint8

	_heifContextNumberOfSequenceTracks func(*heifContext) int
	_heifContextGetTrackIds            func(*heifContext, *uint32)
	_heifContextGetTrack               func(*heifContext, uint32) *heifTrack
	_heifTrackGetTrackHandlerType      func(*heifTrack) uint32
	_heifTrackGetTimescale             func(*heifTrack) uint32
	_heifTrackRelease                  func(*heifTrack)
	_heifImageGetDuration              func(*heifImage) uint32
	_heifImageGetPrimaryWidth          func(*heifImage) int
	_heifImageGetPrimaryHeight         func(*heifImage) int
	_heifImageRelease                  func(*heifImage)
)

func heifGetVersionNumberMajor() int {
	return int(_heifGetVersionNumberMajor())
}

func heifGetVersionNumberMinor() int {
	return int(_heifGetVersionNumberMinor())
}

func heifCheckFiletype(data []byte) int {
	return _heifCheckFiletype(&data[0], uint64(len(data)))
}

func heifContextAlloc() *heifContext {
	return _heifContextAlloc()
}

func heifContextFree(ctx *heifContext) {
	_heifContextFree(ctx)
}

func heifImageHandleGetWidth(handle *heifImageHandle) int {
	return _heifImageHandleGetWidth(handle)
}

func heifImageHandleGetHeight(handle *heifImageHandle) int {
	return _heifImageHandleGetHeight(handle)
}

func heifImageHandleIsPremultipliedAlpha(handle *heifImageHandle) bool {
	ret := _heifImageHandleIsPremultipliedAlpha(handle)

	return ret != 0
}

func heifImageHandleRelease(handle *heifImageHandle) {
	_heifImageHandleRelease(handle)
}

func heifDecodingOptionsAlloc() *heifDecodingOptions {
	return _heifDecodingOptionsAlloc()
}

func heifDecodingOptionsFree(options *heifDecodingOptions) {
	_heifDecodingOptionsFree(options)
}

func heifImageGetPlaneReadonly(img *heifImage, channel int, stride *int) *uint8 {
	return _heifImageGetPlaneReadonly(img, channel, stride)
}

func heifContextNumberOfSequenceTracks(ctx *heifContext) int {
	return _heifContextNumberOfSequenceTracks(ctx)
}

func heifContextGetTrackIds(ctx *heifContext, ids *uint32) {
	_heifContextGetTrackIds(ctx, ids)
}

func heifContextGetTrack(ctx *heifContext, id uint32) *heifTrack {
	return _heifContextGetTrack(ctx, id)
}

func heifTrackGetTrackHandlerType(t *heifTrack) uint32 {
	return _heifTrackGetTrackHandlerType(t)
}

func heifTrackGetTimescale(t *heifTrack) uint32 {
	return _heifTrackGetTimescale(t)
}

func heifTrackRelease(t *heifTrack) {
	_heifTrackRelease(t)
}

func heifImageGetDuration(img *heifImage) uint32 {
	return _heifImageGetDuration(img)
}

func heifImageGetPrimaryWidth(img *heifImage) int {
	return _heifImageGetPrimaryWidth(img)
}

func heifImageGetPrimaryHeight(img *heifImage) int {
	return _heifImageGetPrimaryHeight(img)
}

func heifImageRelease(img *heifImage) {
	_heifImageRelease(img)
}

// decodeDynamicAll decodes every sequence frame with libheif, or a still image as one frame.
func decodeDynamicAll(data []byte) (*HEIC, error) {
	if info, ok := parseSequence(data); ok {
		return decodeDynamicSequence(data, info, 0)
	}

	img, _, err := decodeDynamic(bytes.NewReader(data), false)
	if err != nil {
		return nil, err
	}

	return &HEIC{Image: []image.Image{img}, Delay: []float64{0}}, nil
}

// decodeDynamicSequence decodes up to want frames from the sequence described by info using libheif,
// or all frames when want is zero. Total decoded pixels must fit within maxSequenceBytes. If libheif
// lacks sequence support or decodes zero frames, it falls back to the pure-Go decoder.
func decodeDynamicSequence(data []byte, info *seqInfo, want int) (*HEIC, error) {
	if want == 0 && uint64(len(info.samples))*uint64(info.width)*uint64(info.height)*4 > maxSequenceBytes {
		return nil, fmt.Errorf("%w: image sequence exceeds memory limit", ErrDecode)
	}

	if hasSequence {
		ctx := heifContextAlloc()
		defer heifContextFree(ctx)

		if e := heifContextReadFromMemoryWithoutCopy(ctx, data); e.Code == 0 {
			h, err := decodeSequenceDynamic(ctx, info, want)
			runtime.KeepAlive(data)
			if err != nil || h != nil {
				return h, err
			}
		}
	}

	if want == 1 {
		img, err := decodePure(data)
		if err != nil {
			return nil, err
		}

		return &HEIC{Image: []image.Image{img}, Delay: []float64{0}}, nil
	}

	return decodePureAll(data)
}

// decodeSequenceDynamic decodes the visual (pict) track, returning up to want NRGBA frames and their delays in seconds,
// or all frames when want is zero. It rejects any frame larger than the sample entry dimensions or any track that exceeds
// maxSeqSamples or maxSequenceBytes, and returns (nil, nil) when no visual track exists or libheif yields zero frames.
func decodeSequenceDynamic(ctx *heifContext, info *seqInfo, want int) (*HEIC, error) {
	n := heifContextNumberOfSequenceTracks(ctx)
	if n <= 0 {
		return nil, nil
	}

	ids := make([]uint32, n)
	heifContextGetTrackIds(ctx, &ids[0])

	var track *heifTrack
	for _, id := range ids {
		t := heifContextGetTrack(ctx, id)
		if t == nil {
			continue
		}
		if heifTrackGetTrackHandlerType(t) == fourccPict {
			track = t
			break
		}
		heifTrackRelease(t)
	}
	if track == nil {
		return nil, nil
	}
	defer heifTrackRelease(track)

	timescale := heifTrackGetTimescale(track)
	if timescale == 0 {
		timescale = 1
	}

	options := heifDecodingOptionsAlloc()
	options.ConvertHdrTo8bit = 1
	defer heifDecodingOptionsFree(options)

	h := &HEIC{}
	var total uint64
	for want == 0 || len(h.Image) < want {
		var himg *heifImage
		e := heifTrackDecodeNextImage(track, &himg, heifColorspaceRGB, heifChromaInterleavedRGBA, options)
		if e.Code == heifErrorEndOfSequence {
			break
		}
		if e.Code != 0 {
			break
		}

		w := heifImageGetPrimaryWidth(himg)
		ht := heifImageGetPrimaryHeight(himg)
		total += uint64(max(w, 0)) * uint64(max(ht, 0)) * 4
		if w > info.width || ht > info.height {
			heifImageRelease(himg)
			return nil, fmt.Errorf("%w: frame decodes at %dx%d, larger than declared %dx%d", ErrDecode, w, ht, info.width,
				info.height)
		}
		if len(h.Image) >= maxSeqSamples || total > maxSequenceBytes {
			heifImageRelease(himg)
			return nil, fmt.Errorf("%w: image sequence exceeds memory limit", ErrDecode)
		}

		var stride int
		plane := heifImageGetPlaneReadonly(himg, heifChannelInterleaved, &stride)
		if plane != nil && w > 0 && ht > 0 {
			src := unsafe.Slice(plane, stride*ht)
			img := image.NewNRGBA(image.Rect(0, 0, w, ht))
			for y := 0; y < ht; y++ {
				copy(img.Pix[y*img.Stride:y*img.Stride+w*4], src[y*stride:y*stride+w*4])
			}

			h.Image = append(h.Image, img)
			h.Delay = append(h.Delay, float64(heifImageGetDuration(himg))/float64(timescale))
		}

		heifImageRelease(himg)
	}

	if len(h.Image) == 0 {
		return nil, nil
	}

	return h, nil
}

type heifContext struct{}
type heifImageHandle struct{}
type heifImage struct{}
type heifTrack struct{}

type heifError struct {
	Code    uint32
	Subcode uint32
	Message *int8
}

type heifDecodingOptions struct {
	Version               uint8
	IgnoreTransformations uint8
	StartProgress         *[0]byte
	OnProgress            *[0]byte
	EndProgress           *[0]byte
	ProgressUserData      *byte
	ConvertHdrTo8bit      uint8
	StrictDecoding        uint8
	DecoderId             *int8
}
