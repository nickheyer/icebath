package pictures

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"hash/crc32"
)

// PNGEncoder writes fast-compressed PNGs from RGB or straight-alpha RGBA buffers using Up filtering.
type PNGEncoder struct {
	zw   *zlib.Writer
	idat bytes.Buffer
	out  bytes.Buffer
	line []byte
}

// Encode encodes RGB pixels as PNG; the slice is valid until the next encode call.
func (e *PNGEncoder) Encode(raw []byte, w, h int) []byte { return e.write(raw, w, h, 3) }

// EncodeAlpha encodes straight-alpha RGBA pixels as PNG; the slice is valid until the next encode call.
func (e *PNGEncoder) EncodeAlpha(raw []byte, w, h int) []byte { return e.write(raw, w, h, 4) }

// write encodes raw w by h pixels with 3 (RGB) or 4 (RGBA) channels as PNG.
func (e *PNGEncoder) write(raw []byte, w, h, channels int) []byte {
	e.idat.Reset()
	if e.zw == nil {
		e.zw, _ = zlib.NewWriterLevel(&e.idat, zlib.BestSpeed)
	} else {
		e.zw.Reset(&e.idat)
	}
	stride := w * channels
	if cap(e.line) < stride+1 {
		e.line = make([]byte, stride+1)
	}
	line := e.line[:stride+1]
	line[0] = 2
	for y := range h {
		cur := raw[y*stride : (y+1)*stride]
		if y == 0 {
			copy(line[1:], cur)
		} else {
			prev := raw[(y-1)*stride : y*stride]
			for i, v := range cur {
				line[1+i] = v - prev[i]
			}
		}
		e.zw.Write(line)
	}
	e.zw.Close()
	e.out.Reset()
	e.out.WriteString("\x89PNG\r\n\x1a\n")
	var hdr [13]byte
	binary.BigEndian.PutUint32(hdr[0:], uint32(w))
	binary.BigEndian.PutUint32(hdr[4:], uint32(h))
	hdr[8], hdr[9] = 8, 2
	if channels == 4 {
		hdr[9] = 6
	}
	e.chunk("IHDR", hdr[:])
	e.chunk("IDAT", e.idat.Bytes())
	e.chunk("IEND", nil)
	return e.out.Bytes()
}

// chunk appends a PNG chunk with length, type, payload, and CRC32.
func (e *PNGEncoder) chunk(kind string, data []byte) {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(data)))
	e.out.Write(n[:])
	e.out.WriteString(kind)
	e.out.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(kind))
	crc.Write(data)
	binary.BigEndian.PutUint32(n[:], crc.Sum32())
	e.out.Write(n[:])
}
