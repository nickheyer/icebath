package tui

import (
	"fmt"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/tty"
)

// stage finds the pictures that the terminal places by screen position in each composed frame, and passes them to the renderer, which
// draws them with that frame. Alpha's placedimages.go was the model for it, made general for every card. A card draws its picture rows
// anywhere. Each picture is drawn together with the frame that shows it, so it follows its box in the same frame whatever moved the box, and
// shows exactly its visible cells.
//
// scene is the last frame's pictures. seen, rev and turned are the frame count and the picture change counts at the last look. hand
// passes the pictures to the renderer, and closed is set once the window is left.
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

// frame finds the pictures placed by position in a newly composed frame, and passes them to the renderer to draw with that frame. The
// stage looks through a frame again only after the frame or the pictures changed. When only the pictures' frames moved on, the stage
// passes the pictures again at their new frames, so an animation writes only its pictures and composes nothing. A model without a stage,
// such as a bare window manager, does not look for pictures.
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

// close takes every picture off the screen and has the terminal release every image when the window is left. Nothing is drawn after it.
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

// toldGraphics tells whoever keeps it what the terminal was found to draw and the way pictures are drawn in it, off the UI loop, once that
// changed.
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
