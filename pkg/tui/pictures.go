package tui

import (
	"fmt"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
)

const (
	// Pause after the last move of a picture placed by position before it is drawn, so scrolling and streaming never send it every frame
	pictureSettle = 120 * time.Millisecond
	// Pause after the screen was erased whole before the pictures it held are drawn again, past the frame that wrote it again
	pictureRepaint = 60 * time.Millisecond
)

// The pictures the terminal places by screen position as the frames show them (alpha's placedimages.go made the kit's, for every card):
// where the last frame shows each, which of those are drawn, the count of the layouts that moved, the frame they were last looked for in,
// and whether the window is being left. A card draws the rows of its pictures anywhere. What survived the composing of a frame is placed,
// what left is taken down at once, what came is drawn once the frames hold still
type stage struct {
	kit     *Kit
	desired []gfx.Spot
	drawn   []gfx.Spot
	gen     int
	seen    uint64
	closed  bool
}

// Time to draw the pictures of a layout that held still since it moved, and to draw them again after the screen was erased whole
type placeMsg struct{ gen int }

// The screen was erased whole and written again, which takes the pictures placed by position with it
type erasedMsg struct{}

// Looks for the pictures placed by position in a frame just composed: a picture whose box held still shows its frame at once, which moves
// an animation on. Once the boxes moved, what left is taken down now and what came is drawn once they hold still. A model with no stage,
// as one made of a window manager alone, looks for none
func (s *stage) frame(lines []uv.Line, serial uint64) {
	if s == nil || s.closed || serial == s.seen {
		return
	}
	s.seen = serial
	g := s.kit.Env.Graphics
	spots := g.Spots(lines)
	if slices.EqualFunc(spots, s.desired, gfx.Spot.Same) {
		for i, spot := range spots {
			if spot != s.desired[i] {
				s.show(spot)
			}
		}
		s.desired = spots
		return
	}
	s.desired = spots
	s.gen++
	kept := s.drawn[:0]
	for _, at := range s.drawn {
		if slices.ContainsFunc(spots, at.Same) {
			kept = append(kept, at)
			continue
		}
		g.TakeDown(at)
	}
	s.drawn = kept
	s.after(pictureSettle)
}

// Shows the frame of a picture drawn already where it stands, as an animation moves on
func (s *stage) show(spot gfx.Spot) {
	at := slices.IndexFunc(s.drawn, spot.Same)
	if at < 0 {
		return
	}
	s.drawn[at] = spot
	s.kit.Env.Graphics.Place(spot)
}

// Asks for the pictures to be drawn after the wait, unless the layout moves again meanwhile
func (s *stage) after(wait time.Duration) {
	gen, send := s.gen, s.kit.Env.Send
	if send == nil {
		return
	}
	time.AfterFunc(wait, func() { send(placeMsg{gen: gen}) })
}

// Draws every picture wanted that is not drawn yet, once the layout held still since it moved
func (s *stage) place(gen int) {
	if s.closed || gen != s.gen {
		return
	}
	g := s.kit.Env.Graphics
	for _, spot := range s.desired {
		if slices.ContainsFunc(s.drawn, spot.Same) {
			continue
		}
		g.Place(spot)
		s.drawn = append(s.drawn, spot)
	}
}

// Takes what the screen being erased took with it as gone, a kitty placement it may have kept taken down, and draws every picture wanted
// again once the frame that wrote the screen again is out
func (s *stage) erased() {
	if s.closed {
		return
	}
	g := s.kit.Env.Graphics
	for _, at := range s.drawn {
		g.TakeDown(at)
	}
	s.drawn = s.drawn[:0]
	s.gen++
	s.after(pictureRepaint)
}

// Takes every picture off the screen and has the terminal let go of every image, as the window is left. Nothing is drawn after it
func (s *stage) close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.drawn, s.desired = nil, nil
	s.kit.Env.Graphics.Release()
}

// Tells whoever keeps it what the terminal was found to draw and the way pictures are drawn in it, off the UI loop, once that changed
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

// Handles a message of the stage, false for any other
func (s *stage) update(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case placeMsg:
		s.place(msg.gen)
	case erasedMsg:
		s.erased()
	default:
		return false
	}
	return true
}
