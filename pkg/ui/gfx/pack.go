package gfx

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// Packet holds an encoded image frame ready for Emit.
type Packet struct {
	s           *Surface
	seq         uint64
	w, h        int
	cols, rows  int
	first, rest []byte
	shm         string
	size        int
	tiles       []pictures.Tile
}

// shmSerial generates unique shared memory object names.
var shmSerial atomic.Uint64

// Pack compresses or encodes an RGB frame off the UI loop into a Packet for Emit.
func (s *Surface) Pack(rgb []byte, w, h, cols, rows int) *Packet {
	if s.proto == None || w <= 0 || h <= 0 || cols <= 0 || rows <= 0 || len(rgb) < w*h*3 {
		return nil
	}
	raw := rgb[:w*h*3]
	p := &Packet{s: s, seq: s.seq.Add(1), w: w, h: h, cols: cols, rows: rows}
	switch s.proto {
	case KittyCells, KittyPlaced:
		if s.proto == KittyCells {
			p.rows = min(rows, pictures.Diacritics())
		}
		if s.t.shared() && s.packShared(p, raw) {
			return p
		}
		s.pack.Lock()
		p.first, p.rest = pictures.KittyChunks(pictures.Deflate(&s.comp, s.zw, raw), s.t.tmux)
		s.pack.Unlock()
	case Sixel:
		cw, ch := s.t.Cell()
		registers, gw, gh := s.t.sixelLimits()
		s.pack.Lock()
		p.tiles = s.six.Encode(raw, w, h, cols, rows, cw, ch, registers, gw, gh)
		s.pack.Unlock()
		for i := range p.tiles {
			p.tiles[i].Data = s.t.wrapBytes(p.tiles[i].Data)
		}
	case ITerm:
		s.pack.Lock()
		seq := pictures.ITermInline(s.png.Encode(raw, w, h), cols, rows)
		s.pack.Unlock()
		p.tiles = []pictures.Tile{{Data: s.t.wrapBytes(seq)}}
	}
	return p
}

// Encoded wraps a pre-encoded Sixel or iTerm2 sequence into a Packet.
func (s *Surface) Encoded(seq []byte, cols, rows int) *Packet {
	if (s.proto != Sixel && s.proto != ITerm) || len(seq) == 0 || cols <= 0 || rows <= 0 {
		return nil
	}
	return &Packet{s: s, seq: s.seq.Add(1), cols: cols, rows: rows, tiles: []pictures.Tile{{Data: s.t.wrapBytes(seq)}}}
}

// packShared writes raw pixels to a POSIX shared memory segment, returning false on failure.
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

// wrapBytes wraps seq for tmux passthrough when running inside tmux.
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
