package images

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/gif"
	"image/png"
	"io"

	"golang.org/x/image/webp"
)

// Verify checks every frame of data and returns the first error. For animated GIF, APNG, and animated WebP,
// it first calls admit with each frame's header dimensions in file order before decoding any pixels, then decodes
// one frame at a time to bound peak memory. Still images and other formats bypass admit and decode via Decode.
func Verify(data []byte, mime string, admit func(width, height int) error) error {
	mime = kind(data, mime)
	width, height, err := Size(data, mime)
	if err != nil {
		return err
	}
	if err := bounded(width, height); err != nil {
		return err
	}
	switch mime {
	case "image/gif":
		return verifyGIF(data, admit)
	case "image/png":
		return verifyPNG(data, admit)
	case "image/webp":
		if canvas, animated := webpAnimation(data); animated {
			return verifyWebP(data, canvas, admit)
		}
	}
	_, err = Decode(data, mime)
	return err
}

// framed annotates err with the 1-based frame index.
func framed(err error, frame int) error {
	return fmt.Errorf("%w (frame %d)", err, frame)
}

// verifyGIF checks every GIF frame via admit, then decodes each frame individually by pairing
// the header and global color table with that frame's preceding extensions, image block, and a trailer.
func verifyGIF(data []byte, admit func(width, height int) error) error {
	if err := gifImages(data, func(one gifImage) error { return admit(one.width, one.height) }); err != nil {
		return err
	}
	count := 0
	return gifImages(data, func(one gifImage) error {
		count++
		alone := io.MultiReader(bytes.NewReader(data[:one.head]), bytes.NewReader(one.blocks), bytes.NewReader([]byte{0x3b}))
		if _, err := gif.Decode(alone); err != nil {
			return framed(err, count)
		}
		return nil
	})
}

// gifImage holds a single GIF frame's raw blocks (including preceding extensions), the header length, and its dimensions.
type gifImage struct {
	blocks        []byte
	head          int
	width, height int
}

// errGIFCut reports GIF data that ends inside a block or before the trailer byte.
var errGIFCut = errors.New("gif: data ends before trailer")

// gifImages walks GIF blocks without decoding LZW pixels and calls visit for each image descriptor.
// It validates block structure matching image/gif (extensions, bounds, color tables, and trailer).
func gifImages(data []byte, visit func(gifImage) error) error {
	if len(data) < 13 {
		return errors.New("gif: truncated header")
	}
	screenWidth, screenHeight, fields := le16(data[6:]), le16(data[8:]), data[10]
	at, global := 13, fields&0x80 != 0
	if global {
		at += 3 * (1 << (1 + int(fields&7)))
	}
	if at > len(data) {
		return errors.New("gif: truncated color table")
	}
	head := at
	// Sub-blocks run from at through their zero terminator.
	skip := func(at int) (int, error) {
		for {
			if at >= len(data) {
				return 0, errGIFCut
			}
			n := int(data[at])
			at++
			if n == 0 {
				return at, nil
			}
			at += n
		}
	}
	from, count := at, 0
	for {
		if at >= len(data) {
			return errGIFCut
		}
		var err error
		switch data[at] {
		case 0x21:
			if at+1 >= len(data) {
				return errGIFCut
			}
			label := data[at+1]
			at += 2
			switch label {
			case 0xf9:
				if at+6 > len(data) {
					return errGIFCut
				}
				if data[at] != 4 {
					return fmt.Errorf("gif: invalid graphic control extension block size: %d", data[at])
				}
				if data[at+5] != 0 {
					return fmt.Errorf("gif: invalid graphic control extension block terminator: %d", data[at+5])
				}
				at += 6
				continue
			case 0x01:
				at += 13
			case 0xfe:
			case 0xff:
				if at >= len(data) {
					return errGIFCut
				}
				at += 1 + int(data[at])
			default:
				return fmt.Errorf("gif: unknown extension 0x%.2x", label)
			}
			if at, err = skip(at); err != nil {
				return err
			}
		case 0x2c:
			if at+10 > len(data) {
				return errGIFCut
			}
			left, top, width, height, local := le16(data[at+1:]), le16(data[at+3:]), le16(data[at+5:]), le16(data[at+7:]), data[at+9]
			if left+width > screenWidth || top+height > screenHeight {
				return errors.New("gif: frame bounds larger than image bounds")
			}
			at += 10
			if local&0x80 != 0 {
				at += 3 * (1 << (1 + int(local&7)))
			} else if !global {
				return errors.New("gif: no color table")
			}
			// The LZW minimum code size comes before the data sub-blocks.
			if at, err = skip(at + 1); err != nil {
				return err
			}
			count++
			if err := visit(gifImage{blocks: data[from:at], head: head, width: width, height: height}); err != nil {
				return err
			}
			from = at
		case 0x3b:
			if count == 0 {
				return errors.New("gif: missing image data")
			}
			return nil
		default:
			return fmt.Errorf("gif: unknown block type: 0x%.2x", data[at])
		}
	}
}

// verifyPNG checks every APNG frame via admit, decodes the default image, and then decodes each fdAT frame individually.
func verifyPNG(data []byte, admit func(width, height int) error) error {
	if err := pngFrames(data, func(one pngFrame) error { return admit(one.width, one.height) }); err != nil {
		return err
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return err
	}
	count := 0
	return pngFrames(data, func(one pngFrame) error {
		count++
		if one.shown {
			return nil
		}
		if _, err := png.Decode(bytes.NewReader(framePNG(data, one))); err != nil {
			return framed(err, count)
		}
		return nil
	})
}

// pngFrame holds an APNG frame's dimensions, whether it reuses the default IDAT image, and its stripped fdAT payloads.
type pngFrame struct {
	width, height int
	shown         bool
	data          [][]byte
}

// pngChunk returns the type, payload, and ending offset for the PNG chunk starting at at.
func pngChunk(data []byte, at int) (string, []byte, int, error) {
	if at+12 > len(data) {
		return "", nil, 0, errors.New("png: data ends before IEND chunk")
	}
	size := uint64(binary.BigEndian.Uint32(data[at:]))
	if size > uint64(len(data)-at-12) {
		return "", nil, 0, errors.New("png: truncated chunk")
	}
	end := at + 12 + int(size)
	return string(data[at+4 : at+8]), data[at+8 : end-4], end, nil
}

// errPNGSequence reports fcTL and fdAT chunks with out-of-order sequence numbers.
var errPNGSequence = errors.New("png: animation chunks out of sequence")

// pngFrames walks PNG chunks without decompressing pixels and calls visit for each APNG frame.
// A PNG without an acTL chunk before IDAT is treated as a still image with zero animation frames.
func pngFrames(data []byte, visit func(pngFrame) error) error {
	var (
		width, height  uint64
		animated, idat bool
		shown          bool
		next           uint32
		open           *pngFrame
	)
	finish := func() error {
		if open == nil {
			return nil
		}
		one := *open
		open = nil
		if !one.shown && len(one.data) == 0 {
			return errors.New("png: an animation frame has no image data")
		}
		return visit(one)
	}
	for at := 8; ; {
		kind, body, end, err := pngChunk(data, at)
		if err != nil {
			return err
		}
		at = end
		switch kind {
		case "IHDR":
			if len(body) >= 8 {
				width, height = uint64(binary.BigEndian.Uint32(body)), uint64(binary.BigEndian.Uint32(body[4:]))
			}
		case "acTL":
			animated = animated || !idat
		case "IDAT":
			idat = true
		case "fcTL":
			if !animated {
				continue
			}
			if len(body) < 26 {
				return errors.New("png: truncated fcTL chunk")
			}
			if binary.BigEndian.Uint32(body) != next {
				return errPNGSequence
			}
			next++
			if err := finish(); err != nil {
				return err
			}
			frameWidth, frameHeight := uint64(binary.BigEndian.Uint32(body[4:])), uint64(binary.BigEndian.Uint32(body[8:]))
			left, top := uint64(binary.BigEndian.Uint32(body[12:])), uint64(binary.BigEndian.Uint32(body[16:]))
			if frameWidth == 0 || frameHeight == 0 || left+frameWidth > width || top+frameHeight > height {
				return errors.New("png: animation frame lies outside canvas")
			}
			if !idat {
				if shown || frameWidth != width || frameHeight != height || left != 0 || top != 0 {
					return errors.New("png: default image frame does not cover canvas")
				}
				shown = true
			}
			open = &pngFrame{width: int(frameWidth), height: int(frameHeight), shown: !idat}
		case "fdAT":
			if !animated {
				continue
			}
			if len(body) < 4 {
				return errors.New("png: truncated fdAT chunk")
			}
			if binary.BigEndian.Uint32(body) != next {
				return errPNGSequence
			}
			next++
			if open == nil || open.shown {
				return errors.New("png: fdAT chunk precedes its fcTL frame")
			}
			open.data = append(open.data, body[4:])
		case "IEND":
			return finish()
		}
	}
}

// framePNG builds a standalone still PNG for one APNG frame using the original IHDR (resized), PLTE, tRNS, and fdAT payloads.
func framePNG(data []byte, one pngFrame) []byte {
	out := []byte("\x89PNG\r\n\x1a\n")
	put := func(kind string, body []byte) {
		out = binary.BigEndian.AppendUint32(out, uint32(len(body)))
		start := len(out)
		out = append(append(out, kind...), body...)
		out = binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[start:]))
	}
	for at := 8; ; {
		kind, body, end, err := pngChunk(data, at)
		if err != nil || kind == "IDAT" || kind == "IEND" {
			break
		}
		switch kind {
		case "IHDR":
			header := bytes.Clone(body)
			if len(header) >= 8 {
				binary.BigEndian.PutUint32(header, uint32(one.width))
				binary.BigEndian.PutUint32(header[4:], uint32(one.height))
			}
			put(kind, header)
		case "PLTE", "tRNS":
			put(kind, body)
		}
		at = end
	}
	for _, part := range one.data {
		put("IDAT", part)
	}
	put("IEND", nil)
	return out
}

// webpAnimation returns the WebP canvas size and whether the VP8X animation flag is set.
func webpAnimation(data []byte) (image.Point, bool) {
	for _, c := range webpChunks(data) {
		if c.kind == "VP8X" && len(c.data) >= 10 {
			return image.Pt(uint24(c.data[4:])+1, uint24(c.data[7:])+1), c.data[0]&0x02 != 0
		}
	}
	return image.Point{}, false
}

// verifyWebP checks every animated WebP frame via admit, then decodes each frame individually.
func verifyWebP(data []byte, canvas image.Point, admit func(width, height int) error) error {
	if err := webpFrames(data, canvas, func(one webpFrame) error { return admit(one.width, one.height) }); err != nil {
		return err
	}
	count := 0
	return webpFrames(data, canvas, func(one webpFrame) error {
		count++
		if _, err := webp.Decode(bytes.NewReader(still(one.chunks, one.width, one.height))); err != nil {
			return framed(err, count)
		}
		return nil
	})
}

// webpFrame stores one animated WebP frame's dimensions and bitstream chunks.
type webpFrame struct {
	width, height int
	chunks        []byte
}

// webpFrames walks ANMF chunks within the RIFF payload without decoding pixels and calls visit for each frame.
func webpFrames(data []byte, canvas image.Point, visit func(webpFrame) error) error {
	end := len(data)
	if declared := 8 + uint64(binary.LittleEndian.Uint32(data[4:])); declared < uint64(end) {
		end = int(declared)
	}
	count := 0
	for at := 12; at < end; {
		if at+8 > end {
			return errors.New("webp: truncated chunk")
		}
		size := uint64(binary.LittleEndian.Uint32(data[at+4:]))
		if size > uint64(end-at-8) {
			return errors.New("webp: truncated chunk")
		}
		body := data[at+8 : at+8+int(size)]
		if string(data[at:at+4]) == "ANMF" {
			if len(body) < 16 {
				return errors.New("webp: truncated ANMF chunk")
			}
			left, top := uint24(body)*2, uint24(body[3:])*2
			width, height := uint24(body[6:])+1, uint24(body[9:])+1
			if left+width > canvas.X || top+height > canvas.Y {
				return errors.New("webp: animation frame lies outside canvas")
			}
			count++
			if err := visit(webpFrame{width: width, height: height, chunks: body[16:]}); err != nil {
				return err
			}
		}
		at += 8 + int(size) + int(size%2)
	}
	if count == 0 {
		return errors.New("webp: animation has no frames")
	}
	return nil
}
