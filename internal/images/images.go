// Package images sniffs, decodes and re-encodes the images a person or a tool hands a model, and finds the image addresses words name.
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
	"math/bits"
	"regexp"
	"slices"
	"strings"

	"github.com/gen2brain/avif"
	"golang.org/x/image/tiff"
	"golang.org/x/image/tiff/lzw"
	"golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/internal/heic"
)

// Most pixels an image may decode to. A larger one counts as a decompression bomb
const MaxPixels = 2 * 89478485

// Image types every vision API reads as they are
var Universal = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// Name endings of the image files and addresses that words name
var Endings = []string{"png", "jpg", "jpeg", "gif", "webp", "bmp", "tiff", "tif", "heic", "heif", "avif", "ico"}

// Refusal of an image whose size marks it as a decompression bomb
type Bomb struct{ Pixels int64 }

func (b *Bomb) Error() string {
	return fmt.Sprintf("Image size (%d pixels) exceeds limit of %d pixels, could be decompression bomb DOS attack.", b.Pixels, MaxPixels)
}

// Types the decoders of this package read
var decodable = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/tiff", "image/heic", "image/avif",
	"image/x-icon"}

// Other names clients send for those types
var aliases = map[string]string{
	"image/jpg": "image/jpeg", "image/pjpeg": "image/jpeg", "image/x-png": "image/png", "image/x-ms-bmp": "image/bmp",
	"image/x-bmp": "image/bmp", "image/tif": "image/tiff", "image/heif": "image/heic", "image/heic-sequence": "image/heic",
	"image/heif-sequence": "image/heic", "image/avif-sequence": "image/avif", "image/vnd.microsoft.icon": "image/x-icon",
	"image/ico": "image/x-icon",
}

// The type the bytes are read as: the given one when a decoder of this package reads it, else the one their first bytes say
func kind(data []byte, mime string) string {
	mime, _, _ = strings.Cut(mime, ";")
	mime = strings.ToLower(strings.TrimSpace(mime))
	if mime = cmp.Or(aliases[mime], mime); slices.Contains(decodable, mime) {
		return mime
	}
	return Sniff(data)
}

// Type of an image from its first bytes, empty when they are no image this package knows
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

// Type of an ISO base media file by the brands of its ftyp box, read no further than the box's own size: AVIF when an AV1 brand is
// among them, HEIC for a HEIF brand
func brand(data []byte) string {
	if len(data) < 12 || string(data[4:8]) != "ftyp" {
		return ""
	}
	head := data[:min(len(data), 64)]
	limit := 16
	if size := int(binary.BigEndian.Uint32(head)); size >= 16 {
		limit = min(size, len(head))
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
	case among("heic", "heix", "heim", "heis", "hevc", "hevx", "mif1", "msf1"):
		return "image/heic"
	}
	return ""
}

// Whether the bytes open as an SVG document: an XML declaration or an svg tag first, and an svg tag in the first 512 bytes
func svg(data []byte) bool {
	head := bytes.TrimPrefix(data[:min(len(data), 512)], []byte("\xef\xbb\xbf"))
	head = bytes.ToLower(bytes.TrimLeft(head, " \t\n\r\v\f"))
	return (bytes.HasPrefix(head, []byte("<?xml")) || bytes.HasPrefix(head, []byte("<svg"))) && bytes.Contains(head, []byte("<svg"))
}

// Width and height of the image from its headers, its pixels left unread: the canvas of an animation, and the image Decode picks from
// an icon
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

// Refusal of a size over MaxPixels, nil for one within it
func bounded(width, height int) error {
	if pixels := int64(width) * int64(height); pixels > MaxPixels {
		return &Bomb{Pixels: pixels}
	}
	return nil
}

// Image the bytes of the type hold: the first frame of an animation drawn on its full canvas, and the largest image of an icon. The type
// is sniffed when none is given or no decoder reads it. An image over MaxPixels is refused with a *Bomb before its pixels are read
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

// PNG bytes of the image of the type: a PNG as it is, any other image's first frame decoded and encoded again. The type is sniffed when
// none is given or no decoder reads it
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

// The first frame of a GIF drawn on its logical screen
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

// Chunks of a WebP container
func webpChunks(data []byte) []chunk {
	var chunks []chunk
	for at := 12; at+8 <= len(data); {
		size := int(binary.LittleEndian.Uint32(data[at+4:]))
		end := at + 8 + size
		if size < 0 || end > len(data) {
			break
		}
		chunks = append(chunks, chunk{kind: string(data[at : at+4]), data: data[at+8 : end]})
		at = end + size%2
	}
	return chunks
}

// Canvas of an extended WebP file, false for a simple one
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

// A WebP image, the first frame of an animation drawn on its canvas
func decodeWebP(data []byte) (image.Image, error) {
	chunks := webpChunks(data)
	var canvas image.Point
	animated := false
	for _, c := range chunks {
		if c.kind == "VP8X" && len(c.data) >= 10 {
			animated = c.data[0]&0x02 != 0
			canvas = image.Pt(uint24(c.data[4:])+1, uint24(c.data[7:])+1)
		}
	}
	if !animated {
		return webp.Decode(bytes.NewReader(data))
	}
	for _, c := range chunks {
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
	return nil, errors.New("webp: the animation holds no frame")
}

// A still WebP file built from the bitstream chunks of one animation frame
func still(frame []byte, width, height int) []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	if bytes.HasPrefix(frame, []byte("ALPH")) {
		header := make([]byte, 10)
		header[0] = 0x10
		put24(header[4:], width-1)
		put24(header[7:], height-1)
		body.WriteString("VP8X")
		body.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(header))))
		body.Write(header)
	}
	body.Write(frame)
	out := []byte("RIFF")
	out = binary.LittleEndian.AppendUint32(out, uint32(body.Len()))
	return append(out, body.Bytes()...)
}

// An image in a HEIF container, read by the decoder of the type its brands say and then by the other, as a HEIF brand may carry AV1
func isoDecode(data []byte, mime string) (image.Image, error) {
	decoders := []func(io.Reader) (image.Image, error){heic.Decode, func(r io.Reader) (image.Image, error) { return avif.Decode(r) }}
	if mime == "image/avif" {
		slices.Reverse(decoders)
	}
	img, err := decoders[0](bytes.NewReader(data))
	if err == nil {
		return img, nil
	}
	if img, other := decoders[1](bytes.NewReader(data)); other == nil {
		return img, nil
	}
	return nil, err
}

// Size of an image in a HEIF container, read the way isoDecode reads its pixels
func isoConfig(data []byte, mime string) (image.Config, error) {
	readers := []func(io.Reader) (image.Config, error){heic.DecodeConfig, avif.DecodeConfig}
	if mime == "image/avif" {
		slices.Reverse(readers)
	}
	config, err := readers[0](bytes.NewReader(data))
	if err == nil {
		return config, nil
	}
	if config, other := readers[1](bytes.NewReader(data)); other == nil {
		return config, nil
	}
	return image.Config{}, err
}

// Compressions of a device-independent bitmap
const (
	biRGB            = 0
	biRLE8           = 1
	biRLE4           = 2
	biBitfields      = 3
	biJPEG           = 4
	biPNG            = 5
	biAlphaBitfields = 6
)

// Header of a device-independent bitmap: the pixels of a BMP file and of the bitmap images of an icon
type bitmap struct {
	width, height int
	topDown       bool
	depth         int
	compression   uint32
	// Red, green, blue and alpha bits of a pixel of 16 or 32 bits
	masks   [4]uint32
	palette color.Palette
	// Where the pixels start in the bytes, and how many bytes the header says they take, 0 when it says nothing
	pixels, length int
}

func le16(b []byte) int    { return int(binary.LittleEndian.Uint16(b)) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// The bitmap of a BMP file
func fileBitmap(data []byte) (*bitmap, error) {
	if len(data) < 18 || string(data[:2]) != "BM" {
		return nil, errors.New("bmp: not a BMP file")
	}
	return readBitmap(data, 14, int(le32(data[10:])), false)
}

// The bitmap whose header starts at the offset, its pixels at the offset a BMP file header gives (0 for none). The bitmap of an icon holds
// its mask below its colors, so its height is half the header's, and its 32-bit pixels carry alpha
func readBitmap(data []byte, at, pixels int, icon bool) (*bitmap, error) {
	if at+4 > len(data) {
		return nil, errors.New("bmp: truncated header")
	}
	size := int(le32(data[at:]))
	if size < 12 || size > len(data)-at {
		return nil, fmt.Errorf("bmp: unsupported header size %d", size)
	}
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
		b.width, b.height, b.depth = int(int32(le32(h[4:]))), int(int32(le32(h[8:]))), le16(h[14:])
		if b.height < 0 {
			b.topDown, b.height = true, -b.height
		}
		b.compression, b.length, used = field(16), int(field(20)), int(field(32))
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

// Pixels of the bitmap, and whether they carried alpha of their own. Pixels whose alpha is zero everywhere are read as opaque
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
	stride := (b.width*b.depth + 31) / 32 * 4
	if len(pix) < stride*b.height {
		return nil, false, errors.New("bmp: truncated pixel data")
	}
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

// The bits of the mask scaled to eight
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

// Pixels of a run-length compressed bitmap. Pixels the runs skip keep the first color of the palette, and the runs end with the data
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
	// The pixel of a byte at the place in a run: the byte itself, or one of its two halves high first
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

// An image a bitmap holds as a JPEG or PNG stream, refused with a *Bomb when the stream's image is too large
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

// One image of an icon file: where its bytes are, and its size and depth
type entry struct {
	start, end           int
	width, height, depth int
	png                  bool
}

// The image of an icon file Decode reads: the largest, and the deepest of those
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
		start, length := int(le32(record[12:])), int(le32(record[8:]))
		if start < 6+16*count || start >= len(data) {
			continue
		}
		end := len(data)
		if length > 0 && length <= len(data)-start {
			end = start + length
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
		area, bestArea := one.width*one.height, best.width*best.height
		if !found || area > bestArea || area == bestArea && one.depth > best.depth {
			best, found = one, true
		}
	}
	if !found {
		return entry{}, errors.New("ico: no image of the icon file can be read")
	}
	return best, nil
}

// The image of an icon file that pick chooses, with the transparency of its mask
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
	stride := (b.width + 31) / 32 * 4
	at, colors := len(part)-stride*b.height, 0
	if b.compression == biRGB || b.compression == biBitfields || b.compression == biAlphaBitfields {
		colors = (b.width*b.depth + 31) / 32 * 4 * b.height
	}
	if at < b.pixels+colors {
		return out, nil
	}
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

// The image as non-premultiplied RGBA pixels
func nrgba(img image.Image) *image.NRGBA {
	if out, ok := img.(*image.NRGBA); ok {
		return out
	}
	bounds := img.Bounds()
	out := image.NewNRGBA(image.Rectangle{Max: bounds.Size()})
	draw.Draw(out, out.Bounds(), img, bounds.Min, draw.Src)
	return out
}

// Tags of a TIFF directory this package reads itself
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

// The first directory of a TIFF file: each tag's numbers, and its bytes as stored
type ifd struct {
	data   []byte
	order  binary.ByteOrder
	values map[uint16][]int
	raw    map[uint16][]byte
}

// Bytes of one value of each field type of a TIFF directory
var fieldWidths = map[uint16]int{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 6: 1, 7: 1, 8: 2, 9: 4, 10: 8, 11: 4, 12: 8, 13: 4}

// The first directory of a TIFF file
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
	at := int(order.Uint32(data[4:]))
	if at < 8 || at > len(data)-2 {
		return nil, errors.New("tiff: the first directory is outside the file")
	}
	count := int(order.Uint16(data[at:]))
	if at+2+12*count > len(data) {
		return nil, errors.New("tiff: truncated directory")
	}
	d := &ifd{data: data, order: order, values: map[uint16][]int{}, raw: map[uint16][]byte{}}
	for i := range count {
		record := data[at+2+12*i:]
		tag, form, n := order.Uint16(record), order.Uint16(record[2:]), int(order.Uint32(record[4:]))
		width, ok := fieldWidths[form]
		if !ok || n < 0 || n > len(data)/width {
			continue
		}
		var value []byte
		if size := width * n; size <= 4 {
			value = record[8 : 8+size]
		} else {
			offset := int(order.Uint32(record[8:]))
			if offset < 0 || offset > len(data)-size {
				continue
			}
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
		return nil, errors.New("tiff: the image has no size")
	}
	return d, nil
}

// The first number of the tag, 0 when the directory lacks it
func (d *ifd) first(tag uint16) int {
	if values := d.values[tag]; len(values) > 0 {
		return values[0]
	}
	return 0
}

// The first page of a TIFF file. JPEG compression is read here, every other one by the TIFF decoder
func decodeTIFF(data []byte) (image.Image, error) {
	d, err := readIFD(data)
	if err != nil {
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

// The page of a TIFF directory whose samples are interleaved, 1, 2, 4, 8 or 16 bits each: gray, palette, RGB, CMYK or YCbCr, uncompressed
// or compressed with LZW, Deflate or PackBits. An extra sample beyond the colors is alpha when the directory says so, else left out
func (d *ifd) samples() (image.Image, error) {
	depth, perPixel, photometric := cmp.Or(d.first(tagBits), 1), cmp.Or(d.first(tagSamples), 1), d.first(tagPhotometric)
	colors := map[int]int{0: 1, 1: 1, 2: 3, 3: 1, 5: 4, 6: 3}[photometric]
	if !slices.Contains([]int{1, 2, 4, 8, 16}, depth) || slices.ContainsFunc(d.values[tagBits], func(v int) bool { return v != depth }) ||
		colors == 0 || perPixel < colors || perPixel > 8 || d.first(tagPlanar) == 2 {
		return nil, errors.New("tiff: unsupported sample layout")
	}
	palette := d.values[tagColorMap]
	if photometric == 3 && (depth > 8 || len(palette) < 3<<depth) {
		return nil, errors.New("tiff: the palette is missing or too short")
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
		if blockWidth <= 0 || blockHeight <= 0 {
			return nil, errors.New("tiff: the tiles have no size")
		}
		across = (width + blockWidth - 1) / blockWidth
	}
	if len(offsets) == 0 || len(lengths) < len(offsets) {
		return nil, errors.New("tiff: the image names no pixel data")
	}
	// Pixels across and down that share one pair of chroma samples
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
	// The sample at the index of a row as stored, and scaled to eight bits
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
	for i, offset := range offsets {
		x0, y0 := i%across*blockWidth, i/across*blockHeight
		if y0 >= height {
			break
		}
		rows := blockHeight
		if !tiled {
			rows = min(blockHeight, height-y0)
		}
		if photometric == 6 {
			unitsAcross, unitsDown, unit := (blockWidth+wide-1)/wide, (rows+tall-1)/tall, wide*tall+2
			block, err := d.block(offset, lengths[i], unitsAcross*unitsDown*unit)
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
		stride := (blockWidth*perPixel*depth + 7) / 8
		block, err := d.block(offset, lengths[i], rows*stride)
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

// A color sample premultiplied by its alpha, divided back out
func unpremultiply(v, a uint8) uint8 {
	if a == 0 {
		return 0
	}
	return uint8(min(int(v)*0xff/int(a), 0xff))
}

// The bytes of one strip or tile, decompressed, of which the page needs the first need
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

// PackBits runs unpacked, no more than need bytes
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

// Samples of rows stored as differences from the sample of the pixel before, summed back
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

// Photometric interpretations of a TIFF page whose JPEG streams hold their samples untransformed
const (
	photometricRGB  = 2
	photometricCMYK = 5
)

// The page of a JPEG-compressed TIFF directory: one whole stream in the old form, or a stream per strip or tile sharing the directory's
// tables
func (d *ifd) jpeg() (image.Image, error) {
	photometric := d.first(tagPhotometric)
	if d.first(tagCompression) == 6 {
		if start, length := d.first(tagJPEGStart), d.first(tagJPEGLength); start > 0 && start < len(d.data) {
			end := len(d.data)
			if length > 0 && length <= len(d.data)-start {
				end = start + length
			}
			return tiffJPEG(spliced(nil, d.data[start:end], photometric), photometric)
		}
	}
	if d.first(tagPlanar) == 2 {
		return nil, errors.New("tiff: JPEG compression with separate color planes is not supported")
	}
	width, height := d.first(tagWidth), d.first(tagHeight)
	offsets, lengths := d.values[tagStrips], d.values[tagStripBytes]
	across, tileWidth, tileHeight := 1, width, cmp.Or(d.first(tagRowsPerStrip), height)
	if tiles := d.values[tagTiles]; len(tiles) > 0 {
		offsets, lengths = tiles, d.values[tagTileBytes]
		tileWidth, tileHeight = d.first(tagTileWidth), d.first(tagTileHeight)
		if tileWidth <= 0 {
			return nil, errors.New("tiff: the tiles have no width")
		}
		across = (width + tileWidth - 1) / tileWidth
	}
	if len(offsets) == 0 || len(lengths) < len(offsets) || tileHeight <= 0 {
		return nil, errors.New("tiff: the image names no pixel data")
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i, offset := range offsets {
		if offset < 0 || lengths[i] <= 0 || offset > len(d.data)-lengths[i] {
			return nil, errors.New("tiff: truncated pixel data")
		}
		piece, err := tiffJPEG(spliced(d.raw[tagTables], d.data[offset:offset+lengths[i]], photometric), photometric)
		if err != nil {
			return nil, err
		}
		at := image.Pt(i%across*tileWidth, i/across*tileHeight)
		bounds := piece.Bounds()
		draw.Draw(canvas, image.Rectangle{Min: at, Max: at.Add(bounds.Size())}, piece, bounds.Min, draw.Src)
	}
	return canvas, nil
}

// One JPEG stream of a TIFF page in the colors the page says, refused with a *Bomb when its image is too large
func tiffJPEG(stream []byte, photometric int) (image.Image, error) {
	img, err := embedded(stream, false)
	if err != nil {
		return nil, err
	}
	// An Adobe stream stores CMYK inverted and the decoder inverts it back, where a TIFF page stores it plain
	if cmyk, ok := img.(*image.CMYK); ok && photometric == photometricCMYK {
		for i, v := range cmyk.Pix {
			cmyk.Pix[i] = 255 - v
		}
	}
	return img, nil
}

// A whole JPEG stream from the tables a TIFF directory shares and one strip or tile. An Adobe marker says the samples of an RGB or CMYK
// page are stored untransformed, which nothing else in the stream says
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

// Every character that counts as a space in words
const spaces = `\s\x{0B}\x{1C}-\x{1F}\x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

var (
	// An image address: http or https, a name with an image ending, and a query
	addressed = regexp.MustCompile(`(?i)https?://[^` + spaces + `<>"']+?\.(?:` + strings.Join(Endings, "|") + `)(?:\?[^` + spaces +
		`<>"']*)?`)
	// Blocks and spans of code, whose addresses name no image for the model
	fences = regexp.MustCompile("(?s)```[^\\n]*\\n.*?```")
	ticks  = regexp.MustCompile("`[^`\\n]+`")
)

// Image addresses the words name outside their blocks and spans of code, each once in the order named, without the punctuation that ends
// a sentence after one
func URLs(text string) []string {
	spans := append(fences.FindAllStringIndex(text, -1), ticks.FindAllStringIndex(text, -1)...)
	var out []string
	for _, at := range addressed.FindAllStringIndex(text, -1) {
		if slices.ContainsFunc(spans, func(span []int) bool { return span[0] <= at[0] && at[0] < span[1] }) {
			continue
		}
		if url := strings.TrimRight(text[at[0]:at[1]], ".,;:!?)]>"); !slices.Contains(out, url) {
			out = append(out, url)
		}
	}
	return out
}
