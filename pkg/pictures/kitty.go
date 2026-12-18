package pictures

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"strconv"
	"strings"
	"sync"

	"github.com/charmbracelet/x/ansi/kitty"
)

// kittyChunk is the max raw byte payload that encodes into 4096 base64 bytes.
const kittyChunk = 4096 / 4 * 3

// diacritics is the number of unique row/column diacritics supported by kitty.Diacritic, counted on first use.
var diacritics = sync.OnceValue(func() int {
	n := 1
	for kitty.Diacritic(n) != kitty.Diacritic(0) {
		n++
	}
	return n
})

// Diacritics returns the number of unique row and column diacritics kitty placeholders encode, which caps the rows and columns of a
// cell-placed kitty image.
func Diacritics() int { return diacritics() }

// KittyCells generates U+10EEEE placeholder rows encoding id in the RGB foreground and optional MSB diacritic.
func KittyCells(id uint32, cols, rows int) []string {
	out := make([]string, rows)
	color := "\x1b[38;2;" + strconv.Itoa(int(id>>16&0xff)) + ";" + strconv.Itoa(int(id>>8&0xff)) + ";" + strconv.Itoa(int(id&0xff)) + "m"
	msb := int(id >> 24)
	for r := range rows {
		var b strings.Builder
		b.WriteString(color)
		for c := range cols {
			b.WriteRune(kitty.Placeholder)
			b.WriteRune(kitty.Diacritic(r))
			b.WriteRune(kitty.Diacritic(c))
			if msb != 0 {
				b.WriteRune(kitty.Diacritic(msb))
			}
		}
		b.WriteString("\x1b[39m")
		out[r] = b.String()
	}
	return out
}

// Deflate compresses raw into buf using zw.
func Deflate(buf *bytes.Buffer, zw *zlib.Writer, raw []byte) []byte {
	buf.Reset()
	zw.Reset(buf)
	zw.Write(raw)
	zw.Close()
	return buf.Bytes()
}

// KittyChunks splits compressed data into the initial base64 payload and any continuation Kitty chunks, wrapping each continuation
// chunk for tmux passthrough when tmux is set.
func KittyChunks(z []byte, tmux bool) (first, rest []byte) {
	enc := base64.StdEncoding
	n := min(len(z), kittyChunk)
	first = make([]byte, enc.EncodedLen(n))
	enc.Encode(first, z[:n])
	if len(z) <= kittyChunk {
		return first, nil
	}
	open, end := "\x1b_G", "\x1b\\"
	if tmux {
		open, end = "\x1bPtmux;\x1b\x1b_G", "\x1b\x1b\\\x1b\\"
	}
	size := 0
	for off := kittyChunk; off < len(z); off += kittyChunk {
		size += len(open) + len("m=1;") + enc.EncodedLen(min(kittyChunk, len(z)-off)) + len(end)
	}
	rest = make([]byte, 0, size)
	for off := kittyChunk; off < len(z); off += kittyChunk {
		m := min(kittyChunk, len(z)-off)
		rest = append(rest, open...)
		if off+m < len(z) {
			rest = append(rest, "m=1;"...)
		} else {
			rest = append(rest, "m=0;"...)
		}
		at := len(rest)
		rest = rest[:at+enc.EncodedLen(m)]
		enc.Encode(rest[at:], z[off:off+m])
		rest = append(rest, end...)
	}
	return first, rest
}

// KittyTransmit builds the kitty sequence that transmits a w by h straight-alpha RGBA frame as image id for display in cols by rows
// placeholder cells (see KittyCells). The frame is zlib-compressed and split into chunks; the terminal answers nothing (q=2), and the
// sequence is never wrapped for tmux because the client that writes it wraps it for its own multiplexer. It returns "" when rgba holds
// fewer than w*h pixels.
func KittyTransmit(id uint32, rgba []byte, w, h, cols, rows int) string {
	if w <= 0 || h <= 0 || len(rgba) < w*h*4 {
		return ""
	}
	var comp bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&comp, zlib.BestCompression)
	first, rest := KittyChunks(Deflate(&comp, zw, rgba[:w*h*4]), false)
	keys := make([]byte, 0, 96)
	keys = append(keys, "a=T,U=1,i="...)
	keys = strconv.AppendUint(keys, uint64(id), 10)
	keys = append(keys, ",f=32,s="...)
	keys = strconv.AppendInt(keys, int64(w), 10)
	keys = append(keys, ",v="...)
	keys = strconv.AppendInt(keys, int64(h), 10)
	keys = append(keys, ",c="...)
	keys = strconv.AppendInt(keys, int64(cols), 10)
	keys = append(keys, ",r="...)
	keys = strconv.AppendInt(keys, int64(rows), 10)
	keys = append(keys, ",t=d,o=z,q=2"...)
	if len(rest) > 0 {
		keys = append(keys, ",m=1"...)
	}
	return "\x1b_G" + string(keys) + ";" + string(first) + "\x1b\\" + string(rest)
}
