package gfx

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
)

// kittyChunk is the raw byte count for one kitty chunk, which encodes to the 4096 base64 characters that the protocol allows
const kittyChunk = 4096 / 4 * 3

// Packet is an opaque packed frame
type Packet struct {
	s           *Surface
	seq         uint64
	w, h        int
	cols, rows  int
	first, rest []byte
	shm         string
	size        int
	tiles       []tile
}

// tile is an image placed at a cell offset within the box
type tile struct {
	col, row int
	data     []byte
}

// shmSerial numbers the shared memory objects that this process makes
var shmSerial atomic.Uint64

// Pack packs a frame of three-byte pixels for a box of cells, or returns nil when there is no graphics protocol, a size is not positive or
// rgb has fewer than w*h*3 bytes. It compresses or encodes every pixel and may write a shared memory object, so it runs off the UI loop,
// which then passes the packet to Emit
func (s *Surface) Pack(rgb []byte, w, h, cols, rows int) *Packet {
	if s.proto == None || w <= 0 || h <= 0 || cols <= 0 || rows <= 0 || len(rgb) < w*h*3 {
		return nil
	}
	raw := rgb[:w*h*3]
	p := &Packet{s: s, seq: s.seq.Add(1), w: w, h: h, cols: cols, rows: rows}
	switch s.proto {
	case KittyCells, KittyPlaced:
		if s.proto == KittyCells {
			p.rows = min(rows, diacritics)
		}
		if s.t.shared() && s.packShared(p, raw) {
			return p
		}
		s.pack.Lock()
		p.first, p.rest = frameChunks(deflate(&s.comp, s.zw, raw), s.t.tmux)
		s.pack.Unlock()
	case Sixel:
		cw, ch := s.t.Cell()
		registers, gw, gh := s.t.sixelLimits()
		s.pack.Lock()
		p.tiles = s.six.encode(raw, w, h, cols, rows, cw, ch, registers, gw, gh)
		s.pack.Unlock()
		for i := range p.tiles {
			p.tiles[i].data = s.t.wrapBytes(p.tiles[i].data)
		}
	case ITerm:
		s.pack.Lock()
		seq := itermSeq(s.png.encode(raw, w, h), cols, rows)
		s.pack.Unlock()
		p.tiles = []tile{{data: s.t.wrapBytes(seq)}}
	}
	return p
}

// Encoded wraps a sixel or iTerm2 sequence encoded elsewhere in a packet drawn from the top left cell in a box of cols by rows cells. It
// returns nil when the protocol is neither sixel nor iTerm2, or when seq or the box is empty
func (s *Surface) Encoded(seq []byte, cols, rows int) *Packet {
	if (s.proto != Sixel && s.proto != ITerm) || len(seq) == 0 || cols <= 0 || rows <= 0 {
		return nil
	}
	return &Packet{s: s, seq: s.seq.Add(1), cols: cols, rows: rows, tiles: []tile{{data: s.t.wrapBytes(seq)}}}
}

// packShared writes the pixels into a fresh shared memory object and stores the object name in the packet. It returns false when the
// machine refuses to create the object
func (s *Surface) packShared(p *Packet, raw []byte) bool {
	name := fmt.Sprintf("icebath-%d-0-%d", os.Getpid(), shmSerial.Add(1))
	if err := shmPut(name, raw); err != nil {
		s.t.dropShm()
		return false
	}
	p.shm, p.size = name, len(raw)
	runtime.AddCleanup(p, shmRemove, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.staleLocked(p.seq) {
		shmRemove(name)
		return true
	}
	s.pending[p.seq] = name
	return true
}

// deflate compresses raw with zw into buf and returns the compressed bytes. The caller picks the compression level when it creates zw
func deflate(buf *bytes.Buffer, zw *zlib.Writer, raw []byte) []byte {
	buf.Reset()
	zw.Reset(buf)
	zw.Write(raw)
	zw.Close()
	return buf.Bytes()
}

// frameChunks returns the first kitty chunk in base64, and every later chunk framed with only its more flag and wrapped for tmux
func frameChunks(z []byte, tmux bool) (first, rest []byte) {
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

// itermLimit is the maximum number of bytes that iTerm2 accepts in one sequence. A larger image uses the multipart form from iTerm2 3.5
// and later: MultipartFile with the arguments, then FilePart sequences with the base64 data, then FileEnd
const itermLimit = 1_048_576

// itermSeq returns an iTerm2 inline image sequence for png, scaled by the terminal over cols by rows cells without moving the cursor. It
// is one File sequence, or the multipart form when the image exceeds itermLimit
func itermSeq(png []byte, cols, rows int) []byte {
	args := "inline=1;size=" + strconv.Itoa(len(png)) + ";width=" + strconv.Itoa(cols) + ";height=" + strconv.Itoa(rows) +
		";preserveAspectRatio=0;doNotMoveCursor=1"
	enc := base64.StdEncoding
	n := enc.EncodedLen(len(png))
	if head := "\x1b]1337;File=" + args + ":"; len(head)+n+1 <= itermLimit {
		out := make([]byte, len(head)+n+1)
		copy(out, head)
		enc.Encode(out[len(head):], png)
		out[len(out)-1] = '\a'
		return out
	}
	const part = "\x1b]1337;FilePart="
	// chunk is the raw byte count for one part: whole base64 quads that keep the part sequence within the limit
	chunk := (itermLimit - len(part) - 1) / 4 * 3
	out := make([]byte, 0, n+len(args)+64+(len(png)/chunk+1)*(len(part)+1))
	out = append(out, "\x1b]1337;MultipartFile="+args+"\a"...)
	for off := 0; off < len(png); off += chunk {
		piece := png[off:min(off+chunk, len(png))]
		out = append(out, part...)
		at := len(out)
		out = out[:at+enc.EncodedLen(len(piece))]
		enc.Encode(out[at:], piece)
		out = append(out, '\a')
	}
	return append(out, "\x1b]1337;FileEnd\a"...)
}

// wrapBytes wraps seq for tmux passthrough, and returns seq unchanged outside tmux
func (t *Terminal) wrapBytes(seq []byte) []byte {
	if !t.tmux {
		return seq
	}
	out := make([]byte, 0, len(seq)+len(seq)/64+16)
	out = append(out, "\x1bPtmux;"...)
	for _, c := range seq {
		if c == 0x1b {
			out = append(out, 0x1b)
		}
		out = append(out, c)
	}
	return append(out, "\x1b\\"...)
}
