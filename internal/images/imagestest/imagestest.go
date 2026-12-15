// Package imagestest builds crafted image inputs for tests: malformed containers, oversized headers,
// and multi-frame animations that exceed pixel limits.
package imagestest

import (
	"bytes"
	"compress/lzw"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
)

func be16(v uint16) []byte { return binary.BigEndian.AppendUint16(nil, v) }
func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
func le24(v int) []byte    { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }

// box frames the joined parts as an ISOBMFF box of type kind.
func box(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return append(append(be32(uint32(8+len(body))), kind...), body...)
}

// EmptyPitm builds an AVIF containing an empty pitm box that triggers an out-of-bounds panic in unguarded parsers.
func EmptyPitm() []byte {
	ftyp := box("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	return append(ftyp, box("meta", []byte{0, 0, 0, 0}, box("iprp", box("ipco")), box("pitm"))...)
}

// WrappedBox builds an AVIF with a 64-bit box size that overflows offset arithmetic in unguarded parsers.
func WrappedBox() []byte {
	ftyp := box("ftyp", []byte("avif"), be32(0), []byte("mif1avif"))
	return bytes.Join([][]byte{ftyp, be32(1), []byte("free"), be64(1<<63 - 8)}, nil)
}

// pngChunk frames body as a PNG chunk of type kind with its checksum.
func pngChunk(kind string, body []byte) []byte {
	typed := append([]byte(kind), body...)
	return append(append(be32(uint32(len(body))), typed...), be32(crc32.ChecksumIEEE(typed))...)
}

// ihdr builds an IHDR chunk with the given dimensions, bit depth, and color type.
func ihdr(width, height uint32, depth, color byte) []byte {
	return pngChunk("IHDR", append(append(be32(width), be32(height)...), depth, color, 0, 0, 0))
}

// zeros returns a tiny valid zlib stream containing 16 zero bytes.
func zeros() []byte {
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	w.Write(make([]byte, 16))
	w.Close()
	return out.Bytes()
}

// PNGHeader returns a PNG signature and valid IHDR chunk declaring width x height RGBA pixels.
func PNGHeader(width, height uint32) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n"), ihdr(width, height, 8, 6)...)
}

// PNGBomb returns a width x height RGBA PNG with a tiny zlib IDAT and IEND.
// An unbounded decoder allocates the full image on reading the header before failing on truncated data.
func PNGBomb(width, height uint32) []byte {
	return bytes.Join([][]byte{PNGHeader(width, height), pngChunk("IDAT", zeros()), pngChunk("IEND", nil)}, nil)
}

// AnimatedPNG returns a width x height 8-bit gray APNG with count full-canvas frames backed by tiny zlib streams.
func AnimatedPNG(width, height uint32, count int) []byte {
	parts := [][]byte{[]byte("\x89PNG\r\n\x1a\n"), ihdr(width, height, 8, 0), pngChunk("acTL", append(be32(uint32(count)), be32(0)...))}
	sequence := uint32(0)
	for frame := range count {
		control := bytes.Join([][]byte{be32(sequence), be32(width), be32(height), be32(0), be32(0), be16(1), be16(10), {0, 0}}, nil)
		parts = append(parts, pngChunk("fcTL", control))
		sequence++
		if frame == 0 {
			parts = append(parts, pngChunk("IDAT", zeros()))
			continue
		}
		parts = append(parts, pngChunk("fdAT", append(be32(sequence), zeros()...)))
		sequence++
	}
	return bytes.Join(append(parts, pngChunk("IEND", nil)), nil)
}

// AnimatedWebP returns a width x height animated WebP with count full-canvas frames containing only a VP8L header.
// width and height must be at most 16384.
func AnimatedWebP(width, height, count int) []byte {
	header := []byte{0x02, 0, 0, 0}
	header = append(append(header, le24(width-1)...), le24(height-1)...)
	body := [][]byte{[]byte("WEBP"), []byte("VP8X"), le32(10), header, []byte("ANIM"), le32(6), make([]byte, 6)}
	bits := uint32(width-1) | uint32(height-1)<<14
	bitstream := append([]byte{0x2f}, le32(bits)...)
	vp8l := append(append([]byte("VP8L"), le32(uint32(len(bitstream)))...), bitstream...)
	if len(bitstream)%2 == 1 {
		vp8l = append(vp8l, 0)
	}
	frame := bytes.Join([][]byte{make([]byte, 6), le24(width - 1), le24(height - 1), make([]byte, 4), vp8l}, nil)
	for range count {
		body = append(body, []byte("ANMF"), le32(uint32(len(frame))), frame)
	}
	joined := bytes.Join(body, nil)
	return append(append([]byte("RIFF"), le32(uint32(len(joined)))...), joined...)
}

// GIFFrames returns a width x height GIF with count valid LZW-encoded frames filled with palette index 0.
func GIFFrames(width, height, count int) []byte {
	var pixels bytes.Buffer
	w := lzw.NewWriter(&pixels, lzw.LSB, 2)
	row := make([]byte, width)
	for range height {
		w.Write(row)
	}
	w.Close()
	image := []byte{0x2c, 0, 0, 0, 0, byte(width), byte(width >> 8), byte(height), byte(height >> 8), 0, 2}
	for data := pixels.Bytes(); len(data) > 0; {
		n := min(len(data), 255)
		image = append(append(image, byte(n)), data[:n]...)
		data = data[n:]
	}
	image = append(image, 0)
	out := []byte("GIF89a")
	out = append(out, byte(width), byte(width>>8), byte(height), byte(height>>8), 0x80, 0, 0)
	out = append(out, 0, 0, 0, 0xff, 0xff, 0xff)
	for range count {
		out = append(out, image...)
	}
	return append(out, 0x3b)
}
