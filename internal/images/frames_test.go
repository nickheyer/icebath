package images

import (
	"bytes"
	"compress/lzw"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"slices"
	"strings"
	"testing"

	"github.com/HugoSmits86/nativewebp"

	"github.com/lotekrelay/icebath/v2/internal/images/imagestest"
)

// recorder returns an admit callback that logs every frame size passed to it.
func recorder() (func(width, height int) error, *[]image.Point) {
	var seen []image.Point
	return func(width, height int) error {
		seen = append(seen, image.Pt(width, height))
		return nil
	}, &seen
}

// pngPart frames body as a PNG chunk of type kind with its checksum.
func pngPart(kind string, body []byte) []byte {
	typed := append([]byte(kind), body...)
	return append(append(be32(uint32(len(body))), typed...), be32(crc32.ChecksumIEEE(typed))...)
}

// grayData returns the raw IDAT payload for a solid-gray PNG at the given size.
func grayData(t *testing.T, size image.Point) []byte {
	t.Helper()
	img := image.NewGray(image.Rectangle{Max: size})
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	data, idat := out.Bytes(), []byte(nil)
	for at := 8; at+12 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[at:]))
		if string(data[at+4:at+8]) == "IDAT" {
			idat = append(idat, data[at+8:at+8+n]...)
		}
		at += 12 + n
	}
	return idat
}

// frameControl returns an fcTL chunk with sequence number sequence for a frame covering rect.
func frameControl(sequence uint32, rect image.Rectangle) []byte {
	body := bytes.Join([][]byte{be32(sequence), be32(uint32(rect.Dx())), be32(uint32(rect.Dy())), be32(uint32(rect.Min.X)),
		be32(uint32(rect.Min.Y)), be16(1), be16(10), {0, 0}}, nil)
	return pngPart("fcTL", body)
}

// frameData returns an fdAT chunk with sequence number sequence holding data.
func frameData(sequence uint32, data []byte) []byte {
	return pngPart("fdAT", append(be32(sequence), data...))
}

// grayAPNG builds a 4x4 8-bit gray APNG with the given acTL frame count, middle chunks, and IEND.
func grayAPNG(frames int, chunks ...[]byte) []byte {
	head := [][]byte{[]byte("\x89PNG\r\n\x1a\n"), pngPart("IHDR", append(append(be32(4), be32(4)...), 8, 0, 0, 0, 0)),
		pngPart("acTL", append(be32(uint32(frames)), be32(0)...))}
	return bytes.Join(append(append(head, chunks...), pngPart("IEND", nil)), nil)
}

// vp8lChunk encodes a solid-white image of the given size and returns its padded VP8L chunk.
func vp8lChunk(t *testing.T, size image.Point) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rectangle{Max: size})
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var out bytes.Buffer
	if err := nativewebp.Encode(&out, img, &nativewebp.Options{CompressionLevel: nativewebp.BestSpeed}); err != nil {
		t.Fatal(err)
	}
	data := out.Bytes()
	at := bytes.Index(data, []byte("VP8L"))
	if at < 0 {
		t.Fatal("WebP encoder omitted VP8L chunk")
	}
	n := int(binary.LittleEndian.Uint32(data[at+4:]))
	part := bytes.Clone(data[at : at+8+n])
	if n%2 == 1 {
		part = append(part, 0)
	}
	return part
}

// animatedWebP builds an animated WebP at canvas size with ANMF chunks placing each frame in its rectangle.
func animatedWebP(canvas image.Point, rects []image.Rectangle, frames ...[]byte) []byte {
	le24 := func(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }
	le32 := func(v int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) }
	header := append(append([]byte{0x02, 0, 0, 0}, le24(canvas.X-1)...), le24(canvas.Y-1)...)
	body := [][]byte{[]byte("WEBP"), []byte("VP8X"), le32(10), header, []byte("ANIM"), le32(6), make([]byte, 6)}
	for i, frame := range frames {
		rect := rects[i]
		payload := bytes.Join([][]byte{le24(rect.Min.X / 2), le24(rect.Min.Y / 2), le24(rect.Dx() - 1), le24(rect.Dy() - 1),
			make([]byte, 4), frame}, nil)
		body = append(body, []byte("ANMF"), le32(len(payload)), payload)
		if len(payload)%2 == 1 {
			body = append(body, []byte{0})
		}
	}
	joined := bytes.Join(body, nil)
	return append(append([]byte("RIFF"), le32(len(joined))...), joined...)
}

// TestVerifyAdmitsEveryFrameInOrder checks that Verify passes each animation frame's dimensions to admit
// in file order, decodes every frame, and skips admit for still images.
func TestVerifyAdmitsEveryFrameInOrder(t *testing.T) {
	palette := color.Palette{color.Black, color.White}
	var animation bytes.Buffer
	gifRects := []image.Rectangle{image.Rect(0, 0, 4, 4), image.Rect(1, 1, 3, 4), image.Rect(3, 3, 4, 4)}
	all := &gif.GIF{Delay: make([]int, len(gifRects))}
	for _, rect := range gifRects {
		all.Image = append(all.Image, image.NewPaletted(rect, palette))
	}
	if err := gif.EncodeAll(&animation, all); err != nil {
		t.Fatal(err)
	}
	apng := grayAPNG(3, frameControl(0, image.Rect(0, 0, 4, 4)), pngPart("IDAT", grayData(t, image.Pt(4, 4))),
		frameControl(1, image.Rect(1, 1, 3, 3)), frameData(2, grayData(t, image.Pt(2, 2))),
		frameControl(3, image.Rect(0, 3, 3, 4)), frameData(4, grayData(t, image.Pt(3, 1))))
	webpRects := []image.Rectangle{image.Rect(0, 0, 4, 4), image.Rect(2, 2, 4, 4)}
	webpFile := animatedWebP(image.Pt(4, 4), webpRects, vp8lChunk(t, image.Pt(4, 4)), vp8lChunk(t, image.Pt(2, 2)))
	var still bytes.Buffer
	if err := png.Encode(&still, image.NewGray(image.Rect(0, 0, 3, 3))); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		data []byte
		want []image.Point
	}{
		{"GIF", animation.Bytes(), []image.Point{{4, 4}, {2, 3}, {1, 1}}},
		{"animated PNG", apng, []image.Point{{4, 4}, {2, 2}, {3, 1}}},
		{"animated WebP", webpFile, []image.Point{{4, 4}, {2, 2}}},
		{"still PNG", still.Bytes(), nil},
	} {
		admit, seen := recorder()
		if err := Verify(c.data, "", admit); err != nil {
			t.Errorf("%s: Verify returned %v, want nil", c.name, err)
		}
		if !slices.Equal(*seen, c.want) {
			t.Errorf("%s: admit saw %v, want %v", c.name, *seen, c.want)
		}
	}
}

// TestVerifyRefusesBeforeDecodingAnyFrame verifies that when admit rejects the last animation frame,
// Verify returns admit's error without allocating a decoded frame.
func TestVerifyRefusesBeforeDecodingAnyFrame(t *testing.T) {
	refused := errors.New("refused")
	for _, c := range []struct {
		name   string
		data   []byte
		frames int
		frame  uint64
	}{
		{"GIF", imagestest.GIFFrames(4000, 4000, 3), 3, 4000 * 4000},
		{"animated PNG", imagestest.AnimatedPNG(8000, 8000, 2), 2, 8000 * 8000},
		{"animated WebP", imagestest.AnimatedWebP(8000, 8000, 2), 2, 8000 * 8000 * 4},
	} {
		count := 0
		admit := func(width, height int) error {
			if count++; count == c.frames {
				return refused
			}
			return nil
		}
		var err error
		if n := allocated(func() { err = Verify(c.data, "", admit) }); n >= c.frame {
			t.Errorf("%s: Verify allocated %d bytes, one frame is %d", c.name, n, c.frame)
		}
		if !errors.Is(err, refused) {
			t.Errorf("%s: Verify returned %v, want admit's error", c.name, err)
		}
	}
}

// TestVerifyDecodesEveryFrame verifies that Verify catches errors in later animation frames (reporting the
// failing frame number) even when Decode succeeds on the first frame.
func TestVerifyDecodesEveryFrame(t *testing.T) {
	var pixels bytes.Buffer
	w := lzw.NewWriter(&pixels, lzw.LSB, 2)
	w.Write(bytes.Repeat([]byte{3}, 16))
	w.Close()
	// An image covering the 4x4 screen with pixels that index past the two-color table.
	outside := append(append([]byte{0x2c, 0, 0, 0, 0, 4, 0, 4, 0, 0, 2, byte(pixels.Len())}, pixels.Bytes()...), 0)
	valid := imagestest.GIFFrames(4, 4, 2)
	badGIF := append(append(bytes.Clone(valid[:len(valid)-1]), outside...), 0x3b)
	badPNG := grayAPNG(2, frameControl(0, image.Rect(0, 0, 4, 4)), pngPart("IDAT", grayData(t, image.Pt(4, 4))),
		frameControl(1, image.Rect(0, 0, 4, 4)), frameData(2, grayData(t, image.Pt(4, 1))))
	cut := vp8lChunk(t, image.Pt(4, 4))
	cut = append(append([]byte("VP8L"), binary.LittleEndian.AppendUint32(nil, 6)...), cut[8:14]...)
	badWebP := animatedWebP(image.Pt(4, 4), []image.Rectangle{image.Rect(0, 0, 4, 4), image.Rect(0, 0, 4, 4)},
		vp8lChunk(t, image.Pt(4, 4)), cut)
	for _, c := range []struct {
		name string
		data []byte
		last string
	}{
		{"GIF", badGIF, "(frame 3)"},
		{"animated PNG", badPNG, "(frame 2)"},
		{"animated WebP", badWebP, "(frame 2)"},
	} {
		if _, err := Decode(c.data, ""); err != nil {
			t.Fatalf("%s: decoding first frame returned %v", c.name, err)
		}
		admit, _ := recorder()
		if err := Verify(c.data, "", admit); err == nil || !strings.HasSuffix(err.Error(), c.last) {
			t.Errorf("%s: Verify returned %v, want an error ending %q", c.name, err, c.last)
		}
	}
}

// TestVerifyRefusesMalformedAnimations verifies that Verify rejects structurally invalid GIF, APNG, and WebP animations.
func TestVerifyRefusesMalformedAnimations(t *testing.T) {
	valid := imagestest.GIFFrames(4, 4, 2)
	outsideGIF := bytes.Clone(valid)
	// The first image descriptor follows the 19 bytes of header, screen descriptor and color table, and its left edge starts at 20.
	outsideGIF[20] = 1
	first := pngPart("IDAT", grayData(t, image.Pt(4, 4)))
	small := grayData(t, image.Pt(2, 2))
	vp8l := vp8lChunk(t, image.Pt(2, 2))
	for _, c := range []struct {
		name string
		data []byte
	}{
		{"GIF with no trailer", valid[:len(valid)-1]},
		{"GIF image outside the screen", outsideGIF},
		{"animated PNG out of sequence", grayAPNG(2, frameControl(0, image.Rect(0, 0, 4, 4)), first,
			frameControl(2, image.Rect(0, 0, 2, 2)), frameData(1, small))},
		{"animated PNG frame outside the canvas", grayAPNG(2, frameControl(0, image.Rect(0, 0, 4, 4)), first,
			frameControl(1, image.Rect(3, 3, 5, 5)), frameData(2, small))},
		{"animated PNG default frame smaller than the canvas", grayAPNG(1, frameControl(0, image.Rect(0, 0, 2, 2)), first)},
		{"animated PNG frame with no data", grayAPNG(2, frameControl(0, image.Rect(0, 0, 4, 4)), first,
			frameControl(1, image.Rect(0, 0, 2, 2)))},
		{"animated PNG data with no frame", grayAPNG(1, frameControl(0, image.Rect(0, 0, 4, 4)), first, frameData(1, small))},
		{"animated WebP frame outside the canvas", animatedWebP(image.Pt(4, 4), []image.Rectangle{image.Rect(4, 4, 6, 6)}, vp8l)},
		{"animated WebP with no frames", animatedWebP(image.Pt(4, 4), nil)},
	} {
		admit, _ := recorder()
		if err := Verify(c.data, "", admit); err == nil {
			t.Errorf("%s: Verify returned nil, want an error", c.name)
		}
	}
}

// TestWebPFramesDecodeAtTheirDeclaredSize checks that Decode and Verify reject an animated WebP frame
// when its VP8L bitstream is larger than the bounded ANMF dimensions before allocating pixel buffers.
func TestWebPFramesDecodeAtTheirDeclaredSize(t *testing.T) {
	data := animatedWebP(image.Pt(2, 2), []image.Rectangle{image.Rect(0, 0, 2, 2)}, vp8lChunk(t, image.Pt(1024, 1024)))
	var err error
	if n := allocated(func() { _, err = Decode(data, "") }); n >= 1<<20 {
		t.Errorf("Decode allocated %d bytes for a 2x2 frame", n)
	}
	if err == nil {
		t.Error("Decode succeeded for a frame larger than its ANMF chunk declares")
	}
	admit, _ := recorder()
	if n := allocated(func() { err = Verify(data, "", admit) }); n >= 1<<20 {
		t.Errorf("Verify allocated %d bytes for a 2x2 frame", n)
	}
	if err == nil {
		t.Error("Verify succeeded for a frame larger than its ANMF chunk declares")
	}
}
