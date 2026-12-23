// Package images sniffs, decodes, and re-encodes images, and extracts image URLs from text.
package images

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/gen2brain/avif"
	"golang.org/x/image/tiff"
	"golang.org/x/image/tiff/lzw"
	"golang.org/x/image/webp"

	"github.com/lotekrelay/icebath/v2/internal/heic"
	"github.com/lotekrelay/icebath/v2/internal/heic/heif"
)

// MaxPixels is the maximum decoded pixel count allowed before rejecting an image as a decompression bomb.
const MaxPixels = 2 * 89478485

// Universal lists image MIME types accepted directly by vision APIs.
var Universal = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// Endings lists recognized image filename extensions.
var Endings = []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "tiff", "tif", "heic", "heif", "avif", "ico"}

// Bomb is returned when an image's dimensions exceed MaxPixels.
type Bomb struct{ Pixels int64 }

func (b *Bomb) Error() string {
	return fmt.Sprintf("Image size (%d pixels) exceeds limit of %d pixels, could be decompression bomb DOS attack.", b.Pixels, MaxPixels)
}

// decodable lists MIME types supported by Decode.
var decodable = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/tiff", "image/heic", "image/avif",
	"image/x-icon"}

// aliases maps alternate client MIME types to canonical decodable types.
var aliases = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"image/jpg": "image/jpeg", "image/pjpeg": "image/jpeg", "image/x-png": "image/png", "image/x-ms-bmp": "image/bmp",
		"image/x-bmp": "image/bmp", "image/tif": "image/tiff", "image/heif": "image/heic", "image/heic-sequence": "image/heic",
		"image/heif-sequence": "image/heic", "image/avif-sequence": "image/avif", "image/vnd.microsoft.icon": "image/x-icon",
		"image/ico": "image/x-icon",
	}
})

// kind resolves the effective MIME type from mime (if decodable) or Sniff(data).
func kind(data []byte, mime string) string {
	mime, _, _ = strings.Cut(mime, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime = cmp.Or(aliases()[mime], mime); slices.Contains(decodable, mime) {
		return mime
	}
	return Sniff(data)
}

// Sniff detects the MIME type of data from its magic bytes, or returns empty if unrecognized.
func Sniff(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case bytes.HasPrefix(data, []byte("BM")):
		return "image/bmp"
	}
	if mime := brand(data); mime != "" {
		return mime
	}
	switch {
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return "image/tiff"
	case bytes.HasPrefix(data, []byte{0, 0, 1, 0}):
		return "image/x-icon"
	case svg(data):
		return "image/svg+xml"
	}
	return ""
}

// brand identifies AVIF or HEIC from an ISO base media ftyp box without reading past the box size.
func brand(data []byte) string {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return ""
	}
	head := data[:min(len(data), 64)]
	limit := 16
	if size := uint64(binary.BigEndian.Uint32(head)); size >= 16 {
		limit = int(min(size, uint64(len(head))))
	}
	brands := []string{string(head[8:12])}
	for at := 16; at+4 <= limit; at += 4 {
		brands = append(brands, string(head[at:at+4]))
	}
	among := func(names ...string) bool {
		return slices.ContainsFunc(brands, func(b string) bool { return slices.Contains(names, b) })
	}
	switch {
	case among("avif", "avis", "av01"):
		return "image/avif"
	case among("heic", "heix", "heim", "heis", "hevc", "hevx", "hevm", "hevs", "mif1", "msf1"):
		return "image/heic"
	}
	return ""
}

// svg reports whether data starts with an XML declaration or <svg tag within the first 512 bytes.
func svg(data []byte) bool {
	head := bytes.TrimPrefix(data[:min(len(data), 512)], []byte("\xef\xbb\xbf"))
	head = bytes.ToLower(bytes.TrimLeft(head, " \t\n\r\v\f"))
	return (bytes.HasPrefix(head, []byte("<?xml")) || bytes.HasPrefix(head, []byte("<svg"))) && bytes.Contains(head, []byte("<svg"))
}

// Size returns image width and height from headers without decoding pixels.
func Size(data []byte, mime string) (int, int, error) {
	var config image.Config
	var err error
	switch mime = kind(data, mime); mime {
	case "image/png":
		config, err = png.DecodeConfig(bytes.NewReader(data))
	case "image/jpeg":
		config, err = jpeg.DecodeConfig(bytes.NewReader(data))
	case "image/gif":
		config, err = gif.DecodeConfig(bytes.NewReader(data))
	case "image/webp":
		if canvas, ok := webpCanvas(data); ok {
			return canvas.X, canvas.Y, nil
		}
		config, err = webp.DecodeConfig(bytes.NewReader(data))
	case "image/bmp":
		b, err := fileBitmap(data)
		if err != nil {
			return 0, 0, err
		}
		return b.width, b.height, nil
	case "image/tiff":
		d, err := readIFD(data)
		if err != nil {
			return 0, 0, err
		}
		return d.first(tagWidth), d.first(tagHeight), nil
	case "image/heic", "image/avif":
		config, err = isoConfig(data, mime)
	case "image/x-icon":
		e, err := pick(data)
		if err != nil {
			return 0, 0, err
		}
		return e.width, e.height, nil
	default:
		return 0, 0, unknown(mime)
	}
	return config.Width, config.Height, err
}

func unknown(mime string) error {
	return fmt.Errorf("cannot identify image file (%s)", cmp.Or(mime, "unknown type"))
}

// bounded returns an error if dimensions are non-positive or *Bomb if width*height exceeds MaxPixels.
func bounded(width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("image: invalid size %dx%d", width, height)
	}
	if pixels := int64(width) * int64(height); pixels > MaxPixels {
		return &Bomb{Pixels: pixels}
	}
	return nil
}

// Decode decodes data into an image, sniffing the type when mime is empty or unsupported and rejecting sizes over MaxPixels with *Bomb.
func Decode(data []byte, mime string) (image.Image, error) {
	mime = kind(data, mime)
	width, height, err := Size(data, mime)
	if err != nil {
		return nil, err
	}
	if err := bounded(width, height); err != nil {
		return nil, err
	}
	switch mime {
	case "image/png":
		return png.Decode(bytes.NewReader(data))
	case "image/jpeg":
		return jpeg.Decode(bytes.NewReader(data))
	case "image/gif":
		return firstFrame(data, width, height)
	case "image/webp":
		return decodeWebP(data)
	case "image/bmp":
		b, err := fileBitmap(data)
		if err != nil {
			return nil, err
		}
		img, _, err := b.decode(data)
		return img, err
	case "image/tiff":
		return decodeTIFF(data)
	case "image/heic", "image/avif":
		return isoDecode(data, mime)
	case "image/x-icon":
		return decodeIcon(data)
	}
	return nil, unknown(mime)
}

// PNG returns data unchanged if it is already PNG, or decodes and re-encodes the image as PNG.
func PNG(data []byte, mime string) ([]byte, error) {
	if Sniff(data) == "image/png" {
		return data, nil
	}
	img, err := Decode(data, mime)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// firstFrame decodes the first GIF frame onto its full logical canvas.
func firstFrame(data []byte, width, height int) (image.Image, error) {
	frame, err := gif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Src)
	return canvas, nil
}

type chunk struct {
	kind string
	data []byte
}

// webpChunks parses RIFF chunks from a WebP container without 32-bit overflow.
func webpChunks(data []byte) []chunk {
	var chunks []chunk
	for at := 12; at <= len(data)-8; {
		size := uint64(binary.LittleEndian.Uint32(data[at+4:]))
		if size > uint64(len(data)-at-8) {
			break
		}
		end := at + 8 + int(size)
		chunks = append(chunks, chunk{kind: string(data[at : at+4]), data: data[at+8 : end]})
		if size%2 == 1 {
			if end >= len(data) {
				break
			}
			end++
		}
		at = end
	}
	return chunks
}

// webpCanvas extracts the canvas dimensions from an extended VP8X WebP chunk.
func webpCanvas(data []byte) (image.Point, bool) {
	for _, c := range webpChunks(data) {
		if c.kind == "VP8X" && len(c.data) >= 10 {
			return image.Pt(uint24(c.data[4:])+1, uint24(c.data[7:])+1), true
		}
	}
	return image.Point{}, false
}

func uint24(b []byte) int {
	return int(b[0]) | int(b[1])<<8 | int(b[2])<<16
}

func put24(b []byte, v int) {
	b[0], b[1], b[2] = byte(v), byte(v>>8), byte(v>>16)
}

// decodeWebP decodes a static or animated WebP image (first frame only).
func decodeWebP(data []byte) (image.Image, error) {
	canvas, animated := webpAnimation(data)
	if !animated {
		return webp.Decode(bytes.NewReader(data))
	}
	for _, c := range webpChunks(data) {
		if c.kind != "ANMF" || len(c.data) < 16 {
			continue
		}
		width, height := uint24(c.data[6:])+1, uint24(c.data[9:])+1
		if err := bounded(width, height); err != nil {
			return nil, err
		}
		frame, err := webp.Decode(bytes.NewReader(still(c.data[16:], width, height)))
		if err != nil {
			return nil, err
		}
		out := image.NewNRGBA(image.Rectangle{Max: canvas})
		offset := image.Pt(uint24(c.data[0:])*2, uint24(c.data[3:])*2)
		draw.Draw(out, frame.Bounds().Sub(frame.Bounds().Min).Add(offset), frame, frame.Bounds().Min, draw.Over)
		return out, nil
	}
	return nil, errors.New("webp: animation has no frames")
}

// still wraps a single WebP animation frame in a standalone RIFF WebP container. Its VP8X chunk carries
// the bounded ANMF dimensions so the WebP decoder rejects a mismatched VP8/VP8L bitstream before allocating.
// The alpha flag is set when the frame starts with an ALPH chunk.
func still(frame []byte, width, height int) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	header := make([]byte, 10)
	if bytes.HasPrefix(frame, []byte("ALPH")) {
		header[0] = 0x10
	}
	put24(header[4:], width-1)
	put24(header[7:], height-1)
	body.WriteString("VP8X")
	body.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(header))))
	body.Write(header)
	body.Write(frame)
	out := []byte("RIFF")
	out = binary.LittleEndian.AppendUint32(out, uint32(body.Len()))
	return append(out, body.Bytes()...)
}

// isoReader pairs a HEIC or AVIF config reader with its decoder.
type isoReader struct {
	config func([]byte) (image.Config, error)
	decode func([]byte) (image.Image, error)
}

// heicConfig and heicDecode read a HEIC image.
func heicConfig(data []byte) (image.Config, error) { return heic.DecodeConfig(bytes.NewReader(data)) }
func heicDecode(data []byte) (image.Image, error)  { return heic.Decode(bytes.NewReader(data)) }

// isoDecode decodes a HEIC or AVIF container, trying the brand-indicated decoder first and falling back to
// the other. Each decoder runs only after its own config reader reports display dimensions within MaxPixels,
// and any decoded image larger than those dimensions is rejected. If both fail, the first error is returned.
func isoDecode(data []byte, mime string) (image.Image, error) {
	pairs := []isoReader{{heicConfig, heicDecode}, {avifConfig, avifDecode}}
	if mime == "image/avif" {
		slices.Reverse(pairs)
	}
	var first error
	for _, pair := range pairs {
		config, err := pair.config(data)
		if err == nil {
			if err := bounded(config.Width, config.Height); err != nil {
				return nil, err
			}
			var img image.Image
			if img, err = pair.decode(data); err == nil {
				b := img.Bounds()
				if b.Dx() <= config.Width && b.Dy() <= config.Height {
					return img, nil
				}
				err = fmt.Errorf("The image decodes at %dx%d but its header declares %dx%d. Re-encode it and try again.", b.Dx(), b.Dy(),
					config.Width, config.Height)
			} else {
				var bomb *Bomb
				if errors.As(err, &bomb) {
					return nil, err
				}
			}
		}
		if first == nil {
			first = err
		}
	}
	return nil, first
}

// isoConfig reads dimensions from a HEIC/AVIF container using the same fallback order as isoDecode.
func isoConfig(data []byte, mime string) (image.Config, error) {
	readers := []func([]byte) (image.Config, error){heicConfig, avifConfig}
	if mime == "image/avif" {
		slices.Reverse(readers)
	}
	config, err := readers[0](data)
	if err == nil {
		return config, nil
	}
	if config, other := readers[1](data); other == nil {
		return config, nil
	}
	return image.Config{}, err
}

var (
	// errMalformedAVIF reports an AVIF container with malformed box headers or structure.
	errMalformedAVIF = errors.New("The AVIF image has a malformed box structure and cannot be read. Convert it to PNG or JPEG and try again.")
	// errAVIFPlacement reports an AVIF with invalid crop, rotation, or mirror metadata.
	errAVIFPlacement = errors.New("The AVIF image has invalid crop, rotation, or mirror metadata. Convert it to PNG or JPEG and try again.")
)

// avifPlacement reads clean aperture, rotation, and mirror transforms for an AVIF primary item using
// the HEIF container reader. If no placement metadata is readable, ok is false and the image is left untransformed.
func avifPlacement(data []byte) (*heif.Placement, bool) {
	placement, err := heif.ReadPlacement(bytes.NewReader(data))
	return placement, err == nil
}

// avifConfig reads AVIF display dimensions by applying the primary item's clean aperture, rotation, and
// mirror transforms to its declared coded dimensions. Panics inside the AVIF box parser (such as an empty
// pitm box or a wrapping 64-bit box size) are recovered as errMalformedAVIF.
func avifConfig(data []byte) (config image.Config, err error) {
	defer func() {
		if recover() != nil {
			config, err = image.Config{}, errMalformedAVIF
		}
	}()
	if config, err = avif.DecodeConfig(bytes.NewReader(data)); err != nil {
		return image.Config{}, err
	}
	if placement, ok := avifPlacement(data); ok {
		if config.Width, config.Height, err = placement.Size(config.Width, config.Height); err != nil {
			return image.Config{}, errAVIFPlacement
		}
	}
	return config, nil
}

// avifDecode decodes the first AVIF frame and applies the primary item's clean aperture, rotation, and
// mirror transforms so the output matches avifConfig. Before calling avif.Decode, it checks the declared
// coded dimensions against MaxPixels and validates every AV1 Sequence Header OBU against those dimensions.
// Panics inside the AVIF library are recovered as errMalformedAVIF.
func avifDecode(data []byte) (img image.Image, err error) {
	defer func() {
		if recover() != nil {
			img, err = nil, errMalformedAVIF
		}
	}()
	coded, err := avif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if err := bounded(coded.Width, coded.Height); err != nil {
		return nil, err
	}
	if err := validateAVIF(data, coded.Width, coded.Height); err != nil {
		return nil, err
	}
	if img, err = avif.Decode(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	if placement, ok := avifPlacement(data); ok {
		if img, err = placement.Apply(img); err != nil {
			return nil, errAVIFPlacement
		}
	}
	return img, nil
}

// DIB compression method constants.
const (
	biRGB            = 0
	biRLE8           = 1
	biRLE4           = 2
	biBitfields      = 3
	biJPEG           = 4
	biPNG            = 5
	biAlphaBitfields = 6
)

// bitmap stores parsed DIB header metadata for BMP and ICO images.
type bitmap struct {
	width, height int
	topDown       bool
	depth         int
	compression   uint32
	// RGBA bit masks for 16-bit and 32-bit pixels.
	masks   [4]uint32
	palette color.Palette
	// Byte offset to pixel data and declared image data length (0 if unspecified).
	pixels, length int
}

func le16(b []byte) int    { return int(binary.LittleEndian.Uint16(b)) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// fileBitmap parses the DIB header from a BMP file.
func fileBitmap(data []byte) (*bitmap, error) {
	if len(data) < 18 || string(data[:2]) != "BM" {
		return nil, errors.New("bmp: not a BMP file")
	}
	return readBitmap(data, 14, int(le32(data[10:])), false)
}

// readBitmap parses a DIB header starting at offset at. For ICO entries, height is halved (mask excluded) and 32-bit pixels retain alpha.
func readBitmap(data []byte, at, pixels int, icon bool) (*bitmap, error) {
	if at < 0 || at > len(data)-4 {
		return nil, errors.New("bmp: truncated header")
	}
	rawSize := uint64(le32(data[at:]))
	if rawSize < 12 || rawSize > uint64(len(data)-at) {
		return nil, fmt.Errorf("bmp: unsupported header size %d", rawSize)
	}
	size := int(rawSize)
	h := data[at : at+size]
	b := &bitmap{}
	entry, used := 4, 0
	if size == 12 {
		b.width, b.height, b.depth = le16(h[4:]), le16(h[6:]), le16(h[10:])
		entry = 3
	} else {
		if size < 16 {
			return nil, fmt.Errorf("bmp: unsupported header size %d", size)
		}
		field := func(offset int) uint32 {
			if offset+4 <= size {
				return le32(h[offset:])
			}
			return 0
		}
		rawW, rawH := int64(int32(le32(h[4:]))), int64(int32(le32(h[8:])))
		if rawH < 0 {
			b.topDown, rawH = true, -rawH
		}
		if rawW <= 0 || rawH <= 0 || rawW > math.MaxInt32 || rawH > math.MaxInt32 {
			return nil, fmt.Errorf("bmp: invalid size %dx%d", rawW, rawH)
		}
		b.width, b.height, b.depth = int(rawW), int(rawH), le16(h[14:])
		b.compression = field(16)
		if rawLen := uint64(field(20)); rawLen <= uint64(len(data)) {
			b.length = int(rawLen)
		}
		if rawUsed := uint64(field(32)); rawUsed <= 256 {
			used = int(rawUsed)
		} else {
			used = 257
		}
		if os2 := size == 16 || size == 64; os2 && (b.compression == 3 || b.compression == 4) {
			return nil, errors.New("bmp: OS/2 Huffman and RLE24 compression are not supported")
		}
		if size >= 52 {
			b.masks = [4]uint32{field(40), field(44), field(48), field(52)}
		}
	}
	if icon {
		b.height /= 2
	}
	if b.width <= 0 || b.height <= 0 {
		return nil, fmt.Errorf("bmp: invalid size %dx%d", b.width, b.height)
	}
	after := at + size
	if size == 40 && (b.compression == biBitfields || b.compression == biAlphaBitfields) {
		count := 3
		if b.compression == biAlphaBitfields {
			count = 4
		}
		if after+4*count > len(data) {
			return nil, errors.New("bmp: truncated color masks")
		}
		for i := range count {
			b.masks[i] = le32(data[after+4*i:])
		}
		after += 4 * count
	}
	switch b.depth {
	case 1, 2, 4, 8:
		colors := 1 << b.depth
		if used <= 0 || used > colors {
			used = colors
		}
		if after+used*entry > len(data) {
			return nil, errors.New("bmp: truncated palette")
		}
		b.palette = make(color.Palette, colors)
		for i := range colors {
			b.palette[i] = color.RGBA{A: 0xff}
			if i < used {
				p := data[after+i*entry:]
				b.palette[i] = color.RGBA{R: p[2], G: p[1], B: p[0], A: 0xff}
			}
		}
		after += used * entry
	case 16, 24, 32:
	case 0:
		if b.compression != biJPEG && b.compression != biPNG {
			return nil, errors.New("bmp: a bit depth of 0 needs JPEG or PNG compression")
		}
	default:
		return nil, fmt.Errorf("bmp: unsupported bit depth %d", b.depth)
	}
	switch {
	case b.compression == biBitfields || b.compression == biAlphaBitfields:
	case b.depth == 16:
		b.masks = [4]uint32{0x7c00, 0x03e0, 0x001f, 0}
	case b.depth == 32:
		alpha := uint32(0)
		if icon || size >= 56 && b.masks[3] == 0xff000000 {
			alpha = 0xff000000
		}
		b.masks = [4]uint32{0x00ff0000, 0x0000ff00, 0x000000ff, alpha}
	}
	if icon && b.depth == 32 && b.masks[3] == 0 {
		b.masks[3] = 0xff000000
	}
	b.pixels = after
	if pixels >= at+size && pixels < len(data) {
		b.pixels = pixels
	}
	return b, nil
}

// decode extracts bitmap pixels and reports whether non-zero alpha values were present.
func (b *bitmap) decode(data []byte) (image.Image, bool, error) {
	pix := data[b.pixels:]
	switch b.compression {
	case biJPEG, biPNG:
		if b.length > 0 && b.length < len(pix) {
			pix = pix[:b.length]
		}
		img, err := embedded(pix, b.compression == biPNG)
		return img, false, err
	case biRLE8, biRLE4:
		if b.compression == biRLE8 && b.depth != 8 || b.compression == biRLE4 && b.depth != 4 {
			return nil, false, fmt.Errorf("bmp: run-length compression %d does not fit a bit depth of %d", b.compression, b.depth)
		}
		return b.runs(pix), false, nil
	case biRGB, biBitfields, biAlphaBitfields:
	default:
		return nil, false, fmt.Errorf("bmp: unsupported compression %d", b.compression)
	}
	if err := bounded(b.width, b.height); err != nil {
		return nil, false, err
	}
	stride64 := (int64(b.width)*int64(b.depth) + 31) / 32 * 4
	if stride64 <= 0 || stride64*int64(b.height) > int64(len(pix)) {
		return nil, false, errors.New("bmp: truncated pixel data")
	}
	stride := int(stride64)
	row := func(y int) []byte {
		if b.topDown {
			return pix[y*stride : (y+1)*stride]
		}
		return pix[(b.height-1-y)*stride : (b.height-y)*stride]
	}
	if b.depth <= 8 {
		out := image.NewPaletted(image.Rect(0, 0, b.width, b.height), b.palette)
		mask := byte(0xff >> (8 - b.depth))
		for y := range b.height {
			r, line := row(y), out.Pix[y*out.Stride:]
			for x := range b.width {
				bit := x * b.depth
				line[x] = r[bit/8] >> (8 - b.depth - bit%8) & mask
			}
		}
		return out, false, nil
	}
	out := image.NewNRGBA(image.Rect(0, 0, b.width, b.height))
	carried := false
	for y := range b.height {
		r, line := row(y), out.Pix[y*out.Stride:]
		for x := range b.width {
			p := line[x*4 : x*4+4]
			if b.depth == 24 {
				p[0], p[1], p[2], p[3] = r[x*3+2], r[x*3+1], r[x*3], 0xff
				continue
			}
			var v uint32
			if b.depth == 16 {
				v = uint32(le16(r[x*2:]))
			} else {
				v = le32(r[x*4:])
			}
			p[0], p[1], p[2], p[3] = channel(v, b.masks[0]), channel(v, b.masks[1]), channel(v, b.masks[2]), 0xff
			if b.masks[3] != 0 {
				p[3] = channel(v, b.masks[3])
				carried = carried || p[3] != 0
			}
		}
	}
	if b.masks[3] != 0 && !carried {
		for i := 3; i < len(out.Pix); i += 4 {
			out.Pix[i] = 0xff
		}
	}
	return out, carried, nil
}

// channel extracts and scales a masked bitfield channel to 8 bits.
func channel(v, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift, width := bits.TrailingZeros32(mask), bits.OnesCount32(mask)
	v = (v & mask) >> shift
	if width >= 8 {
		return uint8(v >> (width - 8))
	}
	return uint8(v * 255 / (1<<width - 1))
}

// runs decodes RLE4/RLE8 compressed bitmap pixel data.
func (b *bitmap) runs(pix []byte) image.Image {
	out := image.NewPaletted(image.Rect(0, 0, b.width, b.height), b.palette)
	x, y := 0, 0
	set := func(index byte) {
		if x < b.width && y < b.height {
			row := b.height - 1 - y
			if b.topDown {
				row = y
			}
			out.Pix[row*out.Stride+x] = index
		}
		x++
	}
	four := b.compression == biRLE4
	// pixel extracts a full byte for RLE8 or a 4-bit nibble for RLE4.
	pixel := func(value byte, place int) byte {
		switch {
		case !four:
			return value
		case place%2 == 0:
			return value >> 4
		}
		return value & 0x0f
	}
	for at := 0; at+1 < len(pix) && y < b.height; {
		count, value := int(pix[at]), pix[at+1]
		at += 2
		if count > 0 {
			for i := range count {
				set(pixel(value, i))
			}
			continue
		}
		switch value {
		case 0:
			x, y = 0, y+1
		case 1:
			return out
		case 2:
			if at+1 >= len(pix) {
				return out
			}
			x, y = x+int(pix[at]), y+int(pix[at+1])
			at += 2
		default:
			n, length := int(value), int(value)
			if four {
				length = (n + 1) / 2
			}
			for i := range n {
				index := at + i
				if four {
					index = at + i/2
				}
				if index >= len(pix) {
					return out
				}
				set(pixel(pix[index], i))
			}
			at += length + length%2
		}
	}
	return out
}

// embedded decodes an embedded JPEG or PNG stream inside a BMP after checking MaxPixels.
func embedded(stream []byte, isPNG bool) (image.Image, error) {
	decodeConfig, decode := jpeg.DecodeConfig, jpeg.Decode
	if isPNG {
		decodeConfig, decode = png.DecodeConfig, png.Decode
	}
	config, err := decodeConfig(bytes.NewReader(stream))
	if err != nil {
		return nil, err
	}
	if err := bounded(config.Width, config.Height); err != nil {
		return nil, err
	}
	return decode(bytes.NewReader(stream))
}

// entry describes one directory entry in an ICO file.
type entry struct {
	start, end           int
	width, height, depth int
	png                  bool
}

// pick selects the largest (and deepest on tie) readable entry from an ICO file.
func pick(data []byte) (entry, error) {
	if len(data) < 6 || le16(data) != 0 || le16(data[2:]) != 1 && le16(data[2:]) != 2 {
		return entry{}, errors.New("ico: not an icon file")
	}
	count := le16(data[4:])
	if count == 0 || 6+16*count > len(data) {
		return entry{}, errors.New("ico: truncated directory")
	}
	var best entry
	found := false
	for i := range count {
		record := data[6+16*i:]
		rawStart, rawLen := uint64(le32(record[12:])), uint64(le32(record[8:]))
		if rawStart < uint64(6+16*count) || rawStart >= uint64(len(data)) {
			continue
		}
		start := int(rawStart)
		end := len(data)
		if rawLen > 0 && rawLen <= uint64(len(data)-start) {
			end = start + int(rawLen)
		}
		one := entry{start: start, end: end}
		part := data[start:end]
		if bytes.HasPrefix(part, []byte("\x89PNG\r\n\x1a\n")) {
			config, err := png.DecodeConfig(bytes.NewReader(part))
			if err != nil {
				continue
			}
			one.width, one.height, one.depth, one.png = config.Width, config.Height, 32, true
		} else {
			b, err := readBitmap(part, 0, 0, true)
			if err != nil {
				continue
			}
			one.width, one.height, one.depth = b.width, b.height, b.depth
		}
		area, bestArea := int64(one.width)*int64(one.height), int64(best.width)*int64(best.height)
		if !found || area > bestArea || area == bestArea && one.depth > best.depth {
			best, found = one, true
		}
	}
	if !found {
		return entry{}, errors.New("ico: no readable image found")
	}
	return best, nil
}

// decodeIcon decodes the selected ICO entry and applies its AND mask if needed.
func decodeIcon(data []byte) (image.Image, error) {
	e, err := pick(data)
	if err != nil {
		return nil, err
	}
	part := data[e.start:e.end]
	if e.png {
		return png.Decode(bytes.NewReader(part))
	}
	b, err := readBitmap(part, 0, 0, true)
	if err != nil {
		return nil, err
	}
	img, carried, err := b.decode(part)
	if err != nil || carried {
		return img, err
	}
	out := nrgba(img)
	stride64 := (int64(b.width) + 31) / 32 * 4
	maskBytes := stride64 * int64(b.height)
	var colors int64
	if b.compression == biRGB || b.compression == biBitfields || b.compression == biAlphaBitfields {
		colors = (int64(b.width)*int64(b.depth) + 31) / 32 * 4 * int64(b.height)
	}
	if maskBytes > int64(len(part)) || int64(len(part))-maskBytes < int64(b.pixels)+colors {
		return out, nil
	}
	stride := int(stride64)
	at := len(part) - int(maskBytes)
	for y := range b.height {
		row := part[at+(b.height-1-y)*stride:]
		if b.topDown {
			row = part[at+y*stride:]
		}
		for x := range b.width {
			if row[x/8]&(0x80>>(x%8)) != 0 {
				out.Pix[y*out.Stride+x*4+3] = 0
			}
		}
	}
	return out, nil
}

// nrgba converts img to *image.NRGBA.
func nrgba(img image.Image) *image.NRGBA {
	if out, ok := img.(*image.NRGBA); ok {
		return out
	}
	bounds := img.Bounds()
	out := image.NewNRGBA(image.Rectangle{Max: bounds.Size()})
	draw.Draw(out, out.Bounds(), img, bounds.Min, draw.Src)
	return out
}

// TIFF IFD tag numbers.
const (
	tagWidth        = 256
	tagHeight       = 257
	tagBits         = 258
	tagCompression  = 259
	tagPhotometric  = 262
	tagStrips       = 273
	tagSamples      = 277
	tagRowsPerStrip = 278
	tagStripBytes   = 279
	tagPlanar       = 284
	tagPredictor    = 317
	tagColorMap     = 320
	tagTileWidth    = 322
	tagTileHeight   = 323
	tagTiles        = 324
	tagTileBytes    = 325
	tagExtras       = 338
	tagTables       = 347
	tagJPEGStart    = 513
	tagJPEGLength   = 514
	tagSubsampling  = 530
)

// ifd stores parsed integer values and raw bytes from the first TIFF image file directory.
type ifd struct {
	data   []byte
	order  binary.ByteOrder
	values map[uint16][]int
	raw    map[uint16][]byte
}

// fieldWidths holds the byte width of each TIFF field type, indexed by type code, zero for unknown codes.
var fieldWidths = [...]int{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}

// readIFD parses the first TIFF image file directory.
func readIFD(data []byte) (*ifd, error) {
	if len(data) < 8 {
		return nil, errors.New("tiff: truncated header")
	}
	var order binary.ByteOrder
	switch string(data[:4]) {
	case "II*\x00":
		order = binary.LittleEndian
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return nil, errors.New("tiff: malformed header")
	}
	rawAt := uint64(order.Uint32(data[4:]))
	if rawAt < 8 || rawAt > uint64(len(data)-2) {
		return nil, errors.New("tiff: first IFD offset out of bounds")
	}
	at := int(rawAt)
	count := int(order.Uint16(data[at:]))
	if uint64(count)*12 > uint64(len(data)-at-2) {
		return nil, errors.New("tiff: truncated directory")
	}
	d := &ifd{data: data, order: order, values: map[uint16][]int{}, raw: map[uint16][]byte{}}
	for i := range count {
		record := data[at+2+12*i:]
		tag, form, rawN := order.Uint16(record), order.Uint16(record[2:]), uint64(order.Uint32(record[4:]))
		width := 0
		if int(form) < len(fieldWidths) {
			width = fieldWidths[form]
		}
		if width == 0 || rawN > uint64(len(data)/width) {
			continue
		}
		n := int(rawN)
		var value []byte
		if size := width * n; size <= 4 {
			value = record[8 : 8+size]
		} else {
			rawOffset := uint64(order.Uint32(record[8:]))
			if rawOffset > uint64(len(data)-size) {
				continue
			}
			offset := int(rawOffset)
			value = data[offset : offset+size]
		}
		d.raw[tag] = value
		if form != 1 && form != 3 && form != 4 && form != 13 {
			continue
		}
		numbers := make([]int, n)
		for j := range n {
			switch form {
			case 1:
				numbers[j] = int(value[j])
			case 3:
				numbers[j] = int(order.Uint16(value[2*j:]))
			default:
				numbers[j] = int(order.Uint32(value[4*j:]))
			}
		}
		d.values[tag] = numbers
	}
	if d.first(tagWidth) <= 0 || d.first(tagHeight) <= 0 {
		return nil, errors.New("tiff: missing image dimensions")
	}
	return d, nil
}

// first returns the first integer value for tag, or 0 if absent.
func (d *ifd) first(tag uint16) int {
	if values := d.values[tag]; len(values) > 0 {
		return values[0]
	}
	return 0
}

// tileLimit returns n rounded up to the next multiple of 16, matching TIFF's tile-size alignment.
func tileLimit(n int) int64 {
	return (int64(n) + 15) / 16 * 16
}

// validTiles checks declared tile dimensions and total tile pixel budget when the IFD describes a tiled image.
func (d *ifd) validTiles() error {
	if len(d.values[tagTiles]) == 0 && d.first(tagTileWidth) == 0 && d.first(tagTileHeight) == 0 {
		return nil
	}
	width, height := d.first(tagWidth), d.first(tagHeight)
	tileWidth, tileHeight := d.first(tagTileWidth), d.first(tagTileHeight)
	if tileWidth <= 0 || tileHeight <= 0 || int64(tileWidth) > tileLimit(width) || int64(tileHeight) > tileLimit(height) ||
		bounded(tileWidth, tileHeight) != nil {
		return errors.New("tiff: invalid tile dimensions")
	}
	across := int64((width + tileWidth - 1) / tileWidth)
	down := int64((height + tileHeight - 1) / tileHeight)
	tilePixels := int64(tileWidth) * int64(tileHeight)
	if across > 0 && down > 0 && across*down > (2*int64(MaxPixels))/tilePixels {
		return errors.New("tiff: decoded pieces exceed size limit")
	}
	return nil
}

// decodeTIFF decodes the first TIFF page, handling JPEG-in-TIFF and fallback interleaved formats.
func decodeTIFF(data []byte) (image.Image, error) {
	d, err := readIFD(data)
	if err != nil {
		return nil, err
	}
	if err := bounded(d.first(tagWidth), d.first(tagHeight)); err != nil {
		return nil, err
	}
	if err := d.validTiles(); err != nil {
		return nil, err
	}
	switch d.first(tagCompression) {
	case 6, 7:
		return d.jpeg()
	}
	img, err := tiff.Decode(bytes.NewReader(data))
	if err == nil {
		return img, nil
	}
	if img, other := d.samples(); other == nil {
		return img, nil
	}
	return nil, err
}

// samples decodes chunky/interleaved TIFF images (1/2/4/8/16-bit gray, palette, RGB, CMYK, or YCbCr) with optional alpha.
func (d *ifd) samples() (image.Image, error) {
	depth, perPixel, photometric := cmp.Or(d.first(tagBits), 1), cmp.Or(d.first(tagSamples), 1), d.first(tagPhotometric)
	colors := map[int]int{0: 1, 1: 1, 2: 3, 3: 1, 5: 4, 6: 3}[photometric]
	if !slices.Contains([]int{1, 2, 4, 8, 16}, depth) || slices.ContainsFunc(d.values[tagBits], func(v int) bool { return v != depth }) ||
		colors == 0 || perPixel < colors || perPixel > 8 || d.first(tagPlanar) == 2 {
		return nil, errors.New("tiff: unsupported sample layout")
	}
	palette := d.values[tagColorMap]
	if photometric == 3 && (depth > 8 || len(palette) < 3<<depth) {
		return nil, errors.New("tiff: missing or truncated palette")
	}
	alpha, premultiplied := -1, false
	if extras := d.values[tagExtras]; len(extras) > 0 && (extras[0] == 1 || extras[0] == 2) && perPixel > colors {
		alpha, premultiplied = colors, extras[0] == 1
	}
	width, height := d.first(tagWidth), d.first(tagHeight)
	across, blockWidth, blockHeight := 1, width, height
	tiled := len(d.values[tagTiles]) > 0
	offsets, lengths := d.values[tagStrips], d.values[tagStripBytes]
	if rows := d.first(tagRowsPerStrip); rows > 0 && rows < height {
		blockHeight = rows
	}
	if tiled {
		offsets, lengths = d.values[tagTiles], d.values[tagTileBytes]
		blockWidth, blockHeight = d.first(tagTileWidth), d.first(tagTileHeight)
		if blockWidth <= 0 || blockHeight <= 0 || int64(blockWidth) > tileLimit(width) || int64(blockHeight) > tileLimit(height) ||
			bounded(blockWidth, blockHeight) != nil {
			return nil, errors.New("tiff: invalid tile dimensions")
		}
		across = (width + blockWidth - 1) / blockWidth
	}
	if len(offsets) == 0 || len(lengths) < len(offsets) {
		return nil, errors.New("tiff: missing pixel data offsets")
	}
	// YCbCr chroma subsampling factors.
	wide, tall := 1, 1
	if photometric == 6 {
		wide, tall = 2, 2
		if shared := d.values[tagSubsampling]; len(shared) == 2 {
			wide, tall = shared[0], shared[1]
		}
		if depth != 8 || perPixel != 3 || !slices.Contains([]int{1, 2, 4}, wide) || !slices.Contains([]int{1, 2, 4}, tall) {
			return nil, errors.New("tiff: unsupported YCbCr layout")
		}
	}
	top := 1<<depth - 1
	// Read raw sample value at index i and scale to 8 bits.
	stored := func(line []byte, i int) int {
		switch depth {
		case 8:
			return int(line[i])
		case 16:
			return int(d.order.Uint16(line[2*i:]))
		}
		bit := i * depth
		return int(line[bit/8]>>(8-depth-bit%8)) & top
	}
	sample := func(line []byte, i int) uint8 { return uint8(stored(line, i) * 0xff / top) }
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	set := func(x, y int, r, g, b, a uint8) {
		if x >= width || y >= height {
			return
		}
		if premultiplied && a < 0xff {
			r, g, b = unpremultiply(r, a), unpremultiply(g, a), unpremultiply(b, a)
		}
		p := out.Pix[y*out.Stride+x*4:]
		p[0], p[1], p[2], p[3] = r, g, b, a
	}
	var totalBytes, totalPixels int64
	for i, offset := range offsets {
		x0, y0 := i%across*blockWidth, i/across*blockHeight
		if y0 >= height {
			break
		}
		rows := blockHeight
		if !tiled {
			rows = min(blockHeight, height-y0)
		}
		pixels := int64(blockWidth) * int64(rows)
		if pixels <= 0 || pixels > 2*int64(MaxPixels)-totalPixels {
			return nil, errors.New("tiff: decoded pieces exceed size limit")
		}
		totalPixels += pixels
		if photometric == 6 {
			unitsAcross, unitsDown, unit := (blockWidth+wide-1)/wide, (rows+tall-1)/tall, wide*tall+2
			need64 := int64(unitsAcross) * int64(unitsDown) * int64(unit)
			if need64 <= 0 || need64 > int64(MaxPixels)*16-totalBytes {
				return nil, errors.New("tiff: invalid tile dimensions")
			}
			totalBytes += need64
			block, err := d.block(offset, lengths[i], int(need64))
			if err != nil {
				return nil, err
			}
			for u := range unitsAcross * unitsDown {
				data := block[u*unit:]
				for j := range wide * tall {
					r, g, b := color.YCbCrToRGB(data[j], data[unit-2], data[unit-1])
					set(x0+u%unitsAcross*wide+j%wide, y0+u/unitsAcross*tall+j/wide, r, g, b, 0xff)
				}
			}
			continue
		}
		stride64 := (int64(blockWidth)*int64(perPixel)*int64(depth) + 7) / 8
		need64 := int64(rows) * stride64
		if stride64 <= 0 || need64 <= 0 || need64 > int64(MaxPixels)*16-totalBytes {
			return nil, errors.New("tiff: invalid tile dimensions")
		}
		totalBytes += need64
		stride := int(stride64)
		block, err := d.block(offset, lengths[i], int(need64))
		if err != nil {
			return nil, err
		}
		if d.first(tagPredictor) == 2 && depth >= 8 {
			predict(block, stride, perPixel, depth, d.order)
		}
		for y := range rows {
			line := block[y*stride:]
			for x := range blockWidth {
				at := x * perPixel
				r, g, b, a := sample(line, at), uint8(0), uint8(0), uint8(0xff)
				switch photometric {
				case 0:
					r = 0xff - r
					g, b = r, r
				case 1:
					g, b = r, r
				case 2:
					g, b = sample(line, at+1), sample(line, at+2)
				case 3:
					index := stored(line, at)
					r, g, b = uint8(palette[index]>>8), uint8(palette[1<<depth+index]>>8), uint8(palette[2<<depth+index]>>8)
				case 5:
					r, g, b = color.CMYKToRGB(r, sample(line, at+1), sample(line, at+2), sample(line, at+3))
				}
				if alpha >= 0 {
					a = sample(line, at+alpha)
				}
				set(x0+x, y0+y, r, g, b, a)
			}
		}
	}
	return out, nil
}

// unpremultiply reverses premultiplied alpha on a color channel.
func unpremultiply(v, a uint8) uint8 {
	if a == 0 {
		return 0
	}
	return uint8(min(int(v)*0xff/int(a), 0xff))
}

// block reads and decompresses need bytes from a single TIFF strip or tile.
func (d *ifd) block(offset, length, need int) ([]byte, error) {
	if offset < 0 || length <= 0 || offset > len(d.data)-length {
		return nil, errors.New("tiff: truncated pixel data")
	}
	raw := d.data[offset : offset+length]
	var reader io.ReadCloser
	switch compression := d.first(tagCompression); compression {
	case 0, 1:
		reader = io.NopCloser(bytes.NewReader(raw))
	case 5:
		reader = lzw.NewReader(bytes.NewReader(raw), lzw.MSB, 8)
	case 8, 32946:
		var err error
		if reader, err = zlib.NewReader(bytes.NewReader(raw)); err != nil {
			return nil, err
		}
	case 32773:
		reader = io.NopCloser(bytes.NewReader(unpackBits(raw, need)))
	default:
		return nil, fmt.Errorf("tiff: unsupported compression %d", compression)
	}
	defer reader.Close()
	out, err := io.ReadAll(io.LimitReader(reader, int64(need)))
	if len(out) < need {
		return nil, cmp.Or(err, errors.New("tiff: truncated pixel data"))
	}
	return out, nil
}

// unpackBits decompresses PackBits-encoded data up to need bytes.
func unpackBits(raw []byte, need int) []byte {
	var out []byte
	for at := 0; at < len(raw) && len(out) < need; {
		code := int(int8(raw[at]))
		at++
		switch {
		case code >= 0:
			n := min(code+1, len(raw)-at)
			out = append(out, raw[at:at+n]...)
			at += n
		case code != -128 && at < len(raw):
			out = append(out, bytes.Repeat(raw[at:at+1], 1-code)...)
			at++
		}
	}
	return out
}

// predict reverses horizontal differencing (TIFF predictor 2) in place.
func predict(block []byte, stride, perPixel, depth int, order binary.ByteOrder) {
	for at := 0; at+stride <= len(block); at += stride {
		row := block[at : at+stride]
		if depth == 8 {
			for i := perPixel; i < len(row); i++ {
				row[i] += row[i-perPixel]
			}
			continue
		}
		for i := perPixel; i < len(row)/2; i++ {
			order.PutUint16(row[2*i:], order.Uint16(row[2*i:])+order.Uint16(row[2*(i-perPixel):]))
		}
	}
}

// TIFF photometric values for untransformed JPEG color samples.
const (
	photometricRGB  = 2
	photometricCMYK = 5
)

// jpeg decodes JPEG-compressed TIFF pages (single-stream or per-strip/tile with shared tables).
func (d *ifd) jpeg() (image.Image, error) {
	photometric := d.first(tagPhotometric)
	width, height := d.first(tagWidth), d.first(tagHeight)
	if d.first(tagCompression) == 6 {
		if start, length := d.first(tagJPEGStart), d.first(tagJPEGLength); start > 0 && start < len(d.data) {
			end := len(d.data)
			if length > 0 && length <= len(d.data)-start {
				end = start + length
			}
			stream := spliced(nil, d.data[start:end], photometric)
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(stream))
			if err != nil {
				return nil, err
			}
			if err := bounded(cfg.Width, cfg.Height); err != nil {
				return nil, err
			}
			if cfg.Width > width || cfg.Height > height {
				return nil, errors.New("tiff: a strip or tile is larger than its declared size")
			}
			return tiffJPEG(stream, photometric)
		}
	}
	if d.first(tagPlanar) == 2 {
		return nil, errors.New("tiff: JPEG compression with separate color planes is not supported")
	}
	offsets, lengths := d.values[tagStrips], d.values[tagStripBytes]
	across, tileWidth, tileHeight := 1, width, height
	if rows := d.first(tagRowsPerStrip); rows > 0 && rows < height {
		tileHeight = rows
	}
	if tiles := d.values[tagTiles]; len(tiles) > 0 {
		offsets, lengths = tiles, d.values[tagTileBytes]
		tileWidth, tileHeight = d.first(tagTileWidth), d.first(tagTileHeight)
		if tileWidth <= 0 || tileHeight <= 0 || int64(tileWidth) > tileLimit(width) || int64(tileHeight) > tileLimit(height) ||
			bounded(tileWidth, tileHeight) != nil {
			return nil, errors.New("tiff: invalid tile dimensions")
		}
		across = (width + tileWidth - 1) / tileWidth
	}
	if len(offsets) == 0 || len(lengths) < len(offsets) || tileHeight <= 0 {
		return nil, errors.New("tiff: missing pixel data offsets")
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, width, height))
	var totalBytes, totalPixels int64
	for i, offset := range offsets {
		y0 := i / across * tileHeight
		if y0 >= height {
			break
		}
		if offset < 0 || lengths[i] <= 0 || offset > len(d.data)-lengths[i] {
			return nil, errors.New("tiff: truncated pixel data")
		}
		if int64(len(d.raw[tagTables]))+int64(lengths[i]) > int64(MaxPixels)*16-totalBytes {
			return nil, errors.New("tiff: decoded pieces exceed size limit")
		}
		stream := spliced(d.raw[tagTables], d.data[offset:offset+lengths[i]], photometric)
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(stream))
		if err != nil {
			return nil, err
		}
		if err := bounded(cfg.Width, cfg.Height); err != nil {
			return nil, err
		}
		if cfg.Width > tileWidth || cfg.Height > tileHeight {
			return nil, errors.New("tiff: a strip or tile is larger than its declared size")
		}
		pixels := int64(cfg.Width) * int64(cfg.Height)
		pieceBytes := max(int64(len(stream)), pixels*4)
		if pixels > 2*int64(MaxPixels)-totalPixels || pieceBytes > int64(MaxPixels)*16-totalBytes {
			return nil, errors.New("tiff: decoded pieces exceed size limit")
		}
		totalPixels += pixels
		totalBytes += pieceBytes
		piece, err := tiffJPEG(stream, photometric)
		if err != nil {
			return nil, err
		}
		at := image.Pt(i%across*tileWidth, y0)
		bounds := piece.Bounds()
		draw.Draw(canvas, image.Rectangle{Min: at, Max: at.Add(bounds.Size())}, piece, bounds.Min, draw.Src)
	}
	return canvas, nil
}

// tiffJPEG decodes a spliced TIFF JPEG stream and adjusts CMYK inversion when needed.
func tiffJPEG(stream []byte, photometric int) (image.Image, error) {
	img, err := embedded(stream, false)
	if err != nil {
		return nil, err
	}
	// Adobe JPEG inverts CMYK values while TIFF stores plain CMYK, so undo the inversion.
	if cmyk, ok := img.(*image.CMYK); ok && photometric == photometricCMYK {
		for i, v := range cmyk.Pix {
			cmyk.Pix[i] = 255 - v
		}
	}
	return img, nil
}

// spliced combines shared TIFF JPEG tables with a strip/tile payload, adding an Adobe APP14 marker for untransformed RGB/CMYK.
func spliced(tables, piece []byte, photometric int) []byte {
	out := []byte{0xff, 0xd8}
	if photometric == photometricRGB || photometric == photometricCMYK {
		out = append(out, 0xff, 0xee, 0, 14, 'A', 'd', 'o', 'b', 'e', 0, 100, 0, 0, 0, 0, 0)
	}
	if bytes.HasPrefix(tables, []byte{0xff, 0xd8}) {
		out = append(out, bytes.TrimSuffix(tables[2:], []byte{0xff, 0xd9})...)
	}
	return append(out, bytes.TrimPrefix(piece, []byte{0xff, 0xd8})...)
}

// Whitespace character class for URL extraction.
const spaces = `\s\x{0B}\x{1C}-\x{1F}\x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

var (
	// Matches HTTP(S) URLs ending in a recognized image extension.
	addressed = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?i)https?://[^` + spaces + `<>"']+?\.(?:` + strings.Join(Endings, "|") + `)(?:\?[^` + spaces + `<>"']*)?`)
	})
	// Fenced and inline code patterns excluded from URL extraction.
	fences = lazyRegexp("(?s)```[^\\n]*\\n.*?```")
	ticks  = lazyRegexp("`[^`\\n]+`")
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// URLs extracts unique image URLs from text outside code blocks and inline code spans, preserving order.
func URLs(text string) []string {
	spans := append(fences().FindAllStringIndex(text, -1), ticks().FindAllStringIndex(text, -1)...)
	var out []string
	for _, at := range addressed().FindAllStringIndex(text, -1) {
		if slices.ContainsFunc(spans, func(span []int) bool { return span[0] <= at[0] && at[0] < span[1] }) {
			continue
		}
		if url := strings.TrimRight(text[at[0]:at[1]], ".,;:!?)]>"); !slices.Contains(out, url) {
			out = append(out, url)
		}
	}
	return out
}
