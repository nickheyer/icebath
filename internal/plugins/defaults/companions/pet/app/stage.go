package app

import (
	"cmp"
	"context"
	"fmt"
	"image"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Times a state goes through its frames on the stage before the next state shows
const stageLoops = 2

// A floating window that shows a pet go through every state it has in turn, drawn the way the pet is drawn beside the windows
type stage struct {
	c   *companion
	kit *tui.Kit
	// Pet asked for, empty for the one shown, and what reads its sheet: its title, the sheet's bytes and their revision
	name string
	read func(ctx context.Context) (title string, data []byte, revision string, err error)
	// What was read of it: its title, sheet, the box its frames fill, or why it could not be
	title  string
	sheet  *pet.Sheet
	bounds image.Rectangle
	err    error
	// States the pet goes through, Look last for a pet that looks around, their looks once made, the state on the stage, its frame and how
	// often it went through them
	states []pet.State
	looks  map[pet.State]*look
	at     int
	frame  int
	loops  int
	// Clock of the stage, stopped once it closes
	gen    int
	closed bool
}

// Opens the stage for the installed pet of the name, the one shown when none is named
func (c *companion) preview(kit *tui.Kit, name string) tea.Cmd {
	name = strings.TrimSpace(name)
	return kit.WM.OpenHere(&stage{c: c, kit: kit, name: name, read: func(ctx context.Context) (string, []byte, string, error) {
		response, err := c.service.Sheet(ctx, &petv1.SheetRequest{Name: name})
		return cmp.Or(response.GetPet().GetTitle(), name), response.GetData(), response.GetPet().GetRevision(), err
	}})
}

func (s *stage) Title() string {
	if s.title == "" {
		return "Pet"
	}
	return s.title
}

func (s *stage) Key() string         { return "pets.stage." + s.name }
func (s *stage) Floating() bool      { return true }
func (s *stage) MinSize() (int, int) { return 44, 18 }

// Reads the pet's sheet and makes the look of every state off the UI loop, the clock starting once they are made
func (s *stage) Init() tea.Cmd {
	g := s.kit.Env.Graphics
	proto, scale, width, mode := s.c.proto, s.c.set.scale, s.c.set.cols, s.c.set.way
	cw, ch := g.Cell()
	return tui.AsyncTo(s, func() func() tea.Cmd {
		title, data, revision, err := s.read(s.kit.Env.Ctx)
		var sheet *pet.Sheet
		var bounds image.Rectangle
		looks := map[pet.State]*look{}
		states := pet.States
		if err == nil {
			if sheet, err = pet.Decode(data); err == nil {
				bounds = sheet.Bounds()
				if sheet.CanLook() {
					states = append(slices.Clone(states), pet.Look)
				}
				for _, state := range states {
					key := lookKey{revision: revision, state: state, proto: proto, cw: cw, ch: ch, scale: scale, width: width}
					looks[state] = makeLook(g, sheet, bounds, key, mode)
				}
			}
		}
		return func() tea.Cmd {
			if s.closed {
				release(looks)
				return nil
			}
			s.title, s.err = cmp.Or(title, s.name), err
			if err != nil {
				return nil
			}
			s.sheet, s.bounds, s.looks, s.states = sheet, bounds, looks, states
			s.gen++
			return s.tick(s.gen)
		}
	})
}

// Lets go of every look, the terminal letting go of their images
func release(looks map[pet.State]*look) {
	for _, l := range looks {
		l.close()
	}
}

// One beat of the stage's clock: the next frame, the next state once this one went through its frames, the stage drawn again with it
func (s *stage) tick(gen int) tea.Cmd {
	if gen != s.gen || s.closed {
		return nil
	}
	if l := s.looks[s.states[s.at]]; l != nil && l.count() > 0 {
		s.frame++
		if s.frame >= l.count() {
			s.frame = 0
			if s.loops++; s.loops >= stageLoops || l.count() == 1 && s.loops >= 1 {
				s.at, s.loops = (s.at+1)%len(s.states), 0
			}
		}
	}
	return tea.Batch(s.kit.WM.Touch(s), tui.After(s.kit.Env.Ctx, pet.Frame, func() tea.Cmd { return s.tick(gen) }))
}

func (s *stage) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if _, closed := msg.(wm.ClosedMsg); closed {
		s.closed = true
		s.gen++
		release(s.looks)
		s.looks = nil
	}
	return s, nil
}

// The state on the stage and its frame, the pet in the middle, and how it is drawn
func (s *stage) View(w, h int) string {
	t := s.kit.Env.Theme
	switch {
	case s.err != nil:
		return render.Bad(tui.Reason(s.err), t)
	case s.looks == nil:
		return render.Dim("Reading the pet...", t)
	}
	state := s.states[s.at]
	l := s.looks[state]
	lines := []string{render.Heading(string(state), t) + render.Dim(fmt.Sprintf(" · frame %d of %d", s.frame+1, max(l.count(), 1)), t), ""}
	pad := strings.Repeat(" ", max((w-l.cols)/2, 0))
	for _, row := range l.at(s.frame, t.Surface) {
		lines = append(lines, pad+row+"\x1b[m")
	}
	lines = append(lines, "", render.Dim("Drawn with "+s.c.drawnWords()+".", t))
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, w, "")
	}
	return strings.Join(lines[:min(len(lines), h)], "\n")
}
