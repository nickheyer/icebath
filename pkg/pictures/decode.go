// Package pictures reads the image formats icebath takes (PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF and HEIC). It measures an image
// from its header, decodes it only when the memory the decode takes fits a budget, turns it upright by its EXIF orientation, and scales
// it.
package pictures

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"sync"

	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/tiff"
	"golang.org/x/image/webp"

	"github.com/lotekrelay/icebath/v2/internal/images"
)

// maxDecodeBytes caps the working memory of a Decode at 40 megapixels of 4 bytes each.
const maxDecodeBytes = 4 * 40_000_000

// decoding serializes image decoding to bound peak memory across concurrent decodes.
var decoding sync.Mutex

// Decode errors returned for invalid or oversized images.
var (
	ErrFormat  = errors.New("Unsupported image format. Use PNG, JPEG, GIF, WebP, BMP, TIFF, ICO, AVIF, or HEIC.")
	ErrDamaged = errors.New("The image file is damaged and cannot be read. Save it again as PNG or JPEG and retry.")
	ErrEmpty   = errors.New("The image has no pixels.")
	ErrTooBig  = errors.New("The image takes more memory to decode than 40 megapixels do. Use a smaller image.")
	ErrNoIcon  = errors.New("The icon file contains no image.")
	ErrIconCut = errors.New("The icon file is truncated.")
)

// format detects the image container format from magic bytes, returning an empty string if unknown.
// AVIF and HEIC are distinguished by ftyp brands using the same priority order as internal/images.
func format(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return "gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	case bytes.HasPrefix(data, []byte("BM")):
		return "bmp"
	}
	switch images.Sniff(data) {
	case "image/avif":
		return "avif"
	case "image/heic":
		return "heic"
	}
	switch {
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return "tiff"
	case bytes.HasPrefix(data, []byte{0, 0, 1, 0}):
		return "ico"
	}
	return ""
}

// iconLargest selects the largest image entry in an ICO container and reports whether its payload is PNG.
func iconLargest(data []byte) ([]byte, bool, error) {
	if len(data) < 6 {
		return nil, false, ErrIconCut
	}
	count := int(binary.LittleEndian.Uint16(data[4:]))
	best := -1
	var payload []byte
	for i := range count {
		entry := 6 + 16*i
		if entry+16 > len(data) {
			break
		}
		w, h := int(data[entry]), int(data[entry+1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		size, off := int(binary.LittleEndian.Uint32(data[entry+8:])), int(binary.LittleEndian.Uint32(data[entry+12:]))
		if off < 0 || size <= 0 || off+size > len(data) || w*h <= best {
			continue
		}
		best, payload = w*h, data[off:off+size]
	}
	if payload == nil {
		return nil, false, ErrNoIcon
	}
	return payload, bytes.HasPrefix(payload, []byte("\x89PNG\r\n\x1a\n")), nil
}

// iconBitmap decodes a DIB icon entry via bmp.Decode and applies its 32-bit alpha or 1-bit AND mask.
func iconBitmap(dib []byte) (image.Image, error) {
	if len(dib) < 40 {
		return nil, ErrIconCut
	}
	le := binary.LittleEndian
	headerLen, width, doubled, depth := int(le.Uint32(dib)), int(int32(le.Uint32(dib[4:]))), int(int32(le.Uint32(dib[8:]))), int(le.Uint16(dib[14:]))
	height := doubled / 2
	if headerLen < 40 || headerLen > len(dib) || width <= 0 || height <= 0 {
		return nil, ErrFormat
	}
	colors := 0
	if depth <= 8 {
		if colors = int(le.Uint32(dib[32:])); colors == 0 {
			colors = 1 << depth
		}
	}
	pixels := headerLen + 4*colors
	stride := (width*depth + 31) / 32 * 4
	if pixels+stride*height > len(dib) {
		return nil, ErrIconCut
	}
	file := make([]byte, 14, 14+pixels+stride*height)
	file[0], file[1] = 'B', 'M'
	le.PutUint32(file[2:], uint32(14+pixels+stride*height))
	le.PutUint32(file[10:], uint32(14+pixels))
	file = append(file, dib[:pixels+stride*height]...)
	le.PutUint32(file[14+8:], uint32(height))
	le.PutUint32(file[14+20:], uint32(stride*height))
	decoded, err := bmp.Decode(bytes.NewReader(file))
	if err != nil {
		return nil, err
	}
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.Draw(out, out.Rect, decoded, decoded.Bounds().Min, draw.Src)
	rows := dib[pixels:]
	mask := rows[stride*height:]
	maskStride := (width + 31) / 32 * 4
	for y := range height {
		from := height - 1 - y
		for x := range width {
			alpha := uint8(0xff)
			switch {
			case depth == 32:
				alpha = rows[from*stride+4*x+3]
			case len(mask) >= maskStride*height && mask[from*maskStride+x/8]&(0x80>>(x%8)) != 0:
				alpha = 0
			}
			out.Pix[out.PixOffset(x, y)+3] = alpha
		}
	}
	return out, nil
}

// webpFirstFrame extracts the first frame of an animated WebP as a still WebP, or returns data unchanged.
func webpFirstFrame(data []byte) []byte {
	if len(data) < 30 || string(data[12:16]) != "VP8X" || data[20]&0x02 == 0 {
		return data
	}
	for off := 12; off+8 <= len(data); {
		kind := string(data[off : off+4])
		rawSize := uint64(binary.LittleEndian.Uint32(data[off+4:]))
		body := off + 8
		if rawSize > uint64(len(data)-body) {
			break
		}
		size := int(rawSize)
		if kind == "ANMF" && size > 16 {
			frame := data[body+16 : body+size]
			var prefix []byte
			if len(frame) >= 8 && string(frame[:4]) == "ALPH" {
				var vp8x [18]byte
				copy(vp8x[:4], "VP8X")
				binary.LittleEndian.PutUint32(vp8x[4:8], 10)
				vp8x[8] = 0x10
				copy(vp8x[12:18], data[body+6:body+12])
				prefix = vp8x[:]
			}
			pad := len(frame) % 2
			total := len(prefix) + len(frame) + pad
			still := make([]byte, 12, 12+total)
			copy(still, "RIFF")
			binary.LittleEndian.PutUint32(still[4:], uint32(4+total))
			copy(still[8:], "WEBP")
			still = append(still, prefix...)
			still = append(still, frame...)
			if pad == 1 {
				still = append(still, 0)
			}
			return still
		}
		off = body + size + size%2
	}
	return data
}

// configOf reads image dimensions and estimated per-pixel decode memory cost from header bytes. A reader that panics on malformed
// input is reported as ErrDamaged.
func configOf(kind string, data []byte) (width, height int, cost float64, err error) {
	defer func() {
		if recover() != nil {
			width, height, cost, err = 0, 0, 0, ErrDamaged
		}
	}()
	cost = 4
	var cfg image.Config
	switch kind {
	case "png":
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
	case "jpeg":
		if cfg, err = jpeg.DecodeConfig(bytes.NewReader(data)); err == nil {
			cost = jpegCost(data)
		}
	case "gif":
		cfg, err = gif.DecodeConfig(bytes.NewReader(data))
	case "webp":
		cfg, err = webp.DecodeConfig(bytes.NewReader(webpFirstFrame(data)))
	case "bmp":
		cfg, err = bmp.DecodeConfig(bytes.NewReader(data))
	case "tiff":
		cfg, err = tiff.DecodeConfig(bytes.NewReader(data))
	case "avif", "heic":
		// The server's guarded reader measures these. Decoding holds the decoded planes beside the RGBA image, and a 10- or 12-bit image
		// decodes to 16 bits a channel, so a pixel costs 8 bytes.
		cfg.Width, cfg.Height, err = images.Size(data, "image/"+kind)
		cost = 8
	case "ico":
		payload, isPNG, iconErr := iconLargest(data)
		switch {
		case iconErr != nil:
			err = iconErr
		case isPNG:
			cfg, err = png.DecodeConfig(bytes.NewReader(payload))
		case len(payload) < 12:
			err = ErrIconCut
		default:
			cfg.Width = int(int32(binary.LittleEndian.Uint32(payload[4:])))
			cfg.Height = int(int32(binary.LittleEndian.Uint32(payload[8:]))) / 2
		}
	default:
		err = ErrFormat
	}
	if err == nil && (cfg.Width <= 0 || cfg.Height <= 0) {
		err = ErrEmpty
	}
	if cfg.ColorModel == color.RGBA64Model || cfg.ColorModel == color.NRGBA64Model {
		cost = 8
	}
	return cfg.Width, cfg.Height, cost, err
}

// jpegCost estimates per-pixel decode memory cost for a JPEG, accounting for sampling factors and progressive scans.
func jpegCost(data []byte) float64 {
	for off := 2; off+4 <= len(data); {
		if data[off] != 0xff {
			return 4
		}
		marker, size := data[off+1], int(binary.BigEndian.Uint16(data[off+2:]))
		if marker == 0xda || size < 2 || off+2+size > len(data) {
			return 4
		}
		if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
			seg := data[off+4 : off+2+size]
			if len(seg) < 6 || len(seg) < 6+3*int(seg[5]) {
				return 4
			}
			maxH, maxV, samples := 1, 1, 0.0
			for i := range int(seg[5]) {
				maxH, maxV = max(maxH, int(seg[7+3*i]>>4)), max(maxV, int(seg[7+3*i]&0x0f))
			}
			for i := range int(seg[5]) {
				samples += float64(int(seg[7+3*i]>>4)*int(seg[7+3*i]&0x0f)) / float64(maxH*maxV)
			}
			if marker == 0xc2 {
				return samples * 5
			}
			return samples
		}
		off += 2 + size
	}
	return 4
}

// tiffOrientation reads the EXIF orientation tag (1 to 8) from a TIFF IFD, defaulting to 1.
func tiffOrientation(block []byte) int {
	if len(block) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.LittleEndian
	if string(block[:2]) == "MM" {
		order = binary.BigEndian
	} else if string(block[:2]) != "II" {
		return 1
	}
	dir := int(order.Uint32(block[4:]))
	if dir < 0 || dir+2 > len(block) {
		return 1
	}
	for i := range int(order.Uint16(block[dir:])) {
		entry := dir + 2 + 12*i
		if entry+12 > len(block) {
			return 1
		}
		if order.Uint16(block[entry:]) == 0x0112 {
			if value := int(order.Uint16(block[entry+8:])); value >= 1 && value <= 8 {
				return value
			}
			return 1
		}
	}
	return 1
}

// orientation extracts the EXIF orientation tag (1 to 8) from the metadata of a TIFF, JPEG, PNG or WebP image, defaulting to 1. AVIF
// and HEIC carry their rotation in the container, which their decoder applies.
func orientation(kind string, data []byte) int {
	exif := func(block []byte) int { return tiffOrientation(bytes.TrimPrefix(block, []byte("Exif\x00\x00"))) }
	switch kind {
	case "tiff":
		return tiffOrientation(data)
	case "jpeg":
		for off := 2; off+4 <= len(data) && data[off] == 0xff; {
			marker, size := data[off+1], int(binary.BigEndian.Uint16(data[off+2:]))
			if marker == 0xda || size < 2 || off+2+size > len(data) {
				break
			}
			if seg := data[off+4 : off+2+size]; marker == 0xe1 && bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return exif(seg)
			}
			off += 2 + size
		}
	case "png":
		for off := 8; off+12 <= len(data); {
			size := int(binary.BigEndian.Uint32(data[off:]))
			if size < 0 || off+12+size > len(data) {
				break
			}
			switch string(data[off+4 : off+8]) {
			case "eXIf":
				return exif(data[off+8 : off+8+size])
			case "IDAT", "IEND":
				return 1
			}
			off += 12 + size
		}
	case "webp":
		for off := 12; off+8 <= len(data); {
			size := int(binary.LittleEndian.Uint32(data[off+4:]))
			if size < 0 || off+8+size > len(data) {
				break
			}
			if string(data[off:off+4]) == "EXIF" {
				return exif(data[off+8 : off+8+size])
			}
			off += 8 + size + size%2
		}
	}
	return 1
}

// decodeKind decodes data using the detected container format (first frame for animations, largest for ICO). A decoder that panics
// on malformed input is reported as ErrDamaged.
func decodeKind(kind string, data []byte) (img image.Image, err error) {
	defer func() {
		if recover() != nil {
			img, err = nil, ErrDamaged
		}
	}()
	switch kind {
	case "png":
		return png.Decode(bytes.NewReader(data))
	case "jpeg":
		return jpeg.Decode(bytes.NewReader(data))
	case "gif":
		return gif.Decode(bytes.NewReader(data))
	case "webp":
		return webp.Decode(bytes.NewReader(webpFirstFrame(data)))
	case "bmp":
		return bmp.Decode(bytes.NewReader(data))
	case "tiff":
		return tiff.Decode(bytes.NewReader(data))
	case "avif", "heic":
		return images.Decode(data, "image/"+kind)
	case "ico":
		payload, isPNG, err := iconLargest(data)
		if err != nil {
			return nil, err
		}
		if isPNG {
			return png.Decode(bytes.NewReader(payload))
		}
		return iconBitmap(payload)
	}
	return nil, ErrFormat
}

// Resampled scales src to w by h pixels with straight alpha.
func Resampled(src image.Image, w, h int) *image.NRGBA {
	scaled := image.NewRGBA(image.Rect(0, 0, w, h))
	if b := src.Bounds(); b.Dx() == w && b.Dy() == h {
		draw.Draw(scaled, scaled.Rect, src, b.Min, draw.Src)
	} else {
		draw.CatmullRom.Scale(scaled, scaled.Rect, src, b, draw.Src, nil)
	}
	out := image.NewNRGBA(scaled.Rect)
	draw.Draw(out, out.Rect, scaled, image.Point{}, draw.Src)
	return out
}

// upright rotates and flips img according to EXIF orientation turn (1 to 8).
func upright(img *image.NRGBA, turn int) *image.NRGBA {
	if turn <= 1 || turn > 8 {
		return img
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	ow, oh := w, h
	if turn >= 5 {
		ow, oh = h, w
	}
	out := image.NewNRGBA(image.Rect(0, 0, ow, oh))
	for y := range oh {
		for x := range ow {
			var sx, sy int
			switch turn {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			copy(out.Pix[out.PixOffset(x, y):out.PixOffset(x, y)+4], img.Pix[img.PixOffset(sx, sy):img.PixOffset(sx, sy)+4])
		}
	}
	return out
}

// Dimensions returns the upright size of an image, its EXIF orientation applied, read from its header without decoding pixels. An
// image whose decode would take more memory than 40 megapixels of 4 bytes is refused with ErrTooBig.
func Dimensions(data []byte) (int, int, error) {
	kind := format(data)
	width, height, cost, err := configOf(kind, data)
	if err != nil {
		return 0, 0, err
	}
	if float64(width)*float64(height)*cost > maxDecodeBytes {
		return 0, 0, ErrTooBig
	}
	if orientation(kind, data) >= 5 {
		width, height = height, width
	}
	return width, height, nil
}

// Decode decodes an image, turns it upright by its EXIF orientation and scales it to straight alpha within w by h pixels without
// enlarging it. w or h at 0 keeps its own size. An image whose decode would take more memory than 40 megapixels of 4 bytes is refused
// with ErrTooBig before any pixel is decoded.
func Decode(data []byte, w, h int) (*image.NRGBA, error) {
	kind := format(data)
	width, height, cost, err := configOf(kind, data)
	if err != nil {
		return nil, err
	}
	if float64(width)*float64(height)*cost > maxDecodeBytes {
		return nil, ErrTooBig
	}
	turn := orientation(kind, data)
	swapped := turn >= 5
	if swapped {
		width, height = height, width
	}
	decoding.Lock()
	defer decoding.Unlock()
	decoded, err := decodeKind(kind, data)
	if err != nil {
		return nil, err
	}
	fw, fh := width, height
	if w > 0 && h > 0 && (fw > w || fh > h) {
		f := min(float64(w)/float64(fw), float64(h)/float64(fh))
		fw, fh = max(int(math.Round(float64(fw)*f)), 1), max(int(math.Round(float64(fh)*f)), 1)
	}
	if swapped {
		fw, fh = fh, fw
	}
	return upright(Resampled(decoded, fw, fh), turn), nil
}

// Probe reads the image format (png, jpeg, gif, webp, bmp, tiff, ico, avif, or heic) and stored pixel dimensions from headers
// without decoding pixels or applying EXIF orientation. HEIC and AVIF dimensions reflect container rotation and mirroring.
// Unsupported formats return ErrFormat.
func Probe(data []byte) (string, int, int, error) {
	kind := format(data)
	width, height, _, err := configOf(kind, data)
	if err != nil {
		return "", 0, 0, err
	}
	return kind, width, height, nil
}

// Read decodes data at its stored size (first animation frame or largest icon entry, without EXIF orientation), returning the image
// and Probe format name. It decodes nothing when the header counts more pixels than limit, or when the memory the decode takes, which
// a 16-bit image or a progressive JPEG needs more of per pixel, is more than limit pixels of 4 bytes take. Use Read to keep native
// image dimensions, and Decode to turn an image upright and scale it.
func Read(data []byte, limit int64) (image.Image, string, error) {
	kind := format(data)
	width, height, cost, err := configOf(kind, data)
	if err != nil {
		return nil, "", err
	}
	if int64(width)*int64(height) > limit {
		return nil, "", fmt.Errorf("The image is %d by %d pixels, more than the %d-pixel limit. Use a smaller image.", width, height, limit)
	}
	if float64(width)*float64(height)*cost > float64(limit)*4 {
		return nil, "", fmt.Errorf("The image is %d by %d pixels, and decoding it takes more memory than %d pixels may. Use a smaller image, "+
			"or save it again as an 8-bit PNG or a baseline JPEG.", width, height, limit)
	}
	decoding.Lock()
	defer decoding.Unlock()
	img, err := decodeKind(kind, data)
	if err != nil {
		return nil, "", err
	}
	return img, kind, nil
}
