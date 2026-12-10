package tui

import (
	"fmt"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// stage tracks placed images in each composed frame and forwards them to the renderer.
type stage struct {
	kit    *Kit
	hand   func(tty.Pictures)
	scene  gfx.Scene
	looked bool
	seen   uint64
	rev    uint64
	turned uint64
	closed bool
}

// frame scans lines for placed images when the frame or graphics state changes, and updates animated frames without re-scanning.
func (s *stage) frame(lines []uv.Line, serial uint64) {
	if s == nil || s.closed {
		return
	}
	g := s.kit.Env.Graphics
	rev, turned := g.Revision()
	switch {
	case !s.looked || serial != s.seen || rev != s.rev:
		s.scene = g.Scan(lines)
	case turned == s.turned:
		return
	}
	s.looked, s.seen, s.rev, s.turned = true, serial, rev, turned
	if s.hand != nil {
		s.hand(g.Pictures(s.scene))
	}
}

// close clears all placed images and releases graphics resources when the window exits.
func (s *stage) close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.scene = gfx.Scene{}
	if s.hand != nil {
		s.hand(tty.Pictures{})
	}
	s.kit.Env.Graphics.Release()
}

// toldGraphics invokes the graphics report callback off the UI loop when the terminal's graphics state changes.
func (k *Kit) toldGraphics() {
	tell := k.graphics.tell
	if tell == nil {
		return
	}
	g := k.Env.Graphics
	report := g.Report(g.Mode())
	said := fmt.Sprintf("%+v", report)
	if said == k.graphics.told {
		return
	}
	k.graphics.told = said
	go tell(report)
}
