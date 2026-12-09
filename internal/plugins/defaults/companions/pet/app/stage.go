package app

import (
	"cmp"
	"context"
	"image"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// stageLoops is how many times a state goes through its frames on the stage before the next state shows.
const stageLoops = 2

// stageWords has each state's name on the stage.
var stageWords = map[pet.State]string{pet.Idle: "Idle", pet.Wave: "Waving", pet.Run: "Working", pet.Failed: "Failed", pet.Review: "Reviewing",
	pet.Jump: "Jumping", pet.Waiting: "Waiting", pet.Asleep: "Asleep", pet.Look: "Looking around"}

// stage is a floating window that shows a pet going through each of its states in turn, drawn the way the pet beside the windows is drawn.
// name is the requested pet, empty when the stage shows the current pet, and read reads its title, sheet and revision. The sheet's looks are made off the UI
// loop for key, and made again for the new key while making is set once the size, the cell size or the method changes. at is the state
// on the stage, frame its frame and loops how many times it went through its frames. gen is the clock's generation, and since is when the
// read started, which the loading spinner turns from.
type stage struct {
	c        *companion
	kit      *tui.Kit
	name     string
	read     func(ctx context.Context) (title string, data []byte, revision string, err error)
	title    string
	revision string
	sheet    *pet.Sheet
	bounds   image.Rectangle
	err      error
	states   []pet.State
	looks    map[pet.State]*look
	key      lookKey
	making   bool
	at       int
	frame    int
	loops    int
	gen      int
	closed   bool
	since    time.Time
	// scroll scrolls the stage's rows beside its scrollbar while they run past the window
	scroll toolsapp.Scroller
	turns  *wheel.Wheel
}

// preview opens the stage for the installed pet with the name, and for the shown pet when the name is empty.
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

// Init reads the pet's sheet and makes every state's look off the UI loop, with the loading spinner turning until they are made. The clock
// starts once they are made. A failed read raises its reason as a toast, and the stage shows the kit's static failed text.
func (s *stage) Init() tea.Cmd {
	s.since = time.Now()
	g, mode := s.kit.Env.Graphics, s.c.pageMode()
	key := s.c.pageKey("", pet.Idle)
	read := tui.AsyncTo(s, func() func() tea.Cmd {
		title, data, revision, err := s.read(s.kit.Env.Ctx)
		var sheet *pet.Sheet
		var bounds image.Rectangle
		var looks map[pet.State]*look
		states := pet.States
		key.revision = revision
		if err == nil {
			if sheet, err = pet.Decode(data); err == nil {
				bounds = sheet.Bounds()
				if sheet.CanLook() {
					states = append(slices.Clone(states), pet.Look)
				}
				looks = stageLooks(g, sheet, bounds, states, key, mode)
			}
		}
		return func() tea.Cmd {
			if s.closed {
				release(looks)
				return nil
			}
			s.title, s.err = cmp.Or(title, s.name), err
			if err != nil {
				return s.kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			s.revision, s.sheet, s.bounds, s.looks, s.states, s.key = revision, sheet, bounds, looks, states, key
			s.gen++
			return s.tick(s.gen)
		}
	})
	return tea.Batch(read, s.spin())
}

// stageLooks makes every state's look for the key. It scales every frame, so it runs off the UI loop.
func stageLooks(g *gfx.Terminal, sheet *pet.Sheet, bounds image.Rectangle, states []pet.State, key lookKey, mode string) map[pet.State]*look {
	looks := make(map[pet.State]*look, len(states))
	for _, state := range states {
		key.state = state
		looks[state] = makeLook(g, sheet, bounds, key, mode)
	}
	return looks
}

// spin draws the stage again for each spinner frame while the sheet is read, and stops once it is read, failed or the stage closed.
func (s *stage) spin() tea.Cmd {
	if s.closed || s.err != nil || s.looks != nil {
		return nil
	}
	return tea.Batch(s.kit.WM.Touch(s), tui.After(s.kit.Env.Ctx, cards.SpinEvery, s.spin))
}

// release has the terminal delete every look's images.
func release(looks map[pet.State]*look) {
	for _, l := range looks {
		l.close()
	}
}

// remake makes every look again off the UI loop once the size, the cell size or the method changed since they were made. The looks made
// before stay on the stage until the new ones are ready.
func (s *stage) remake() tea.Cmd {
	key := s.c.pageKey(s.revision, pet.Idle)
	if s.making || !s.key.stale(key) {
		return nil
	}
	s.making = true
	g, sheet, bounds, states, mode := s.kit.Env.Graphics, s.sheet, s.bounds, s.states, s.c.pageMode()
	return tui.AsyncTo(s, func() func() tea.Cmd {
		looks := stageLooks(g, sheet, bounds, states, key, mode)
		return func() tea.Cmd {
			s.making = false
			if s.closed {
				release(looks)
				return nil
			}
			release(s.looks)
			s.looks, s.key = looks, key
			s.looks[s.states[s.at]].show(s.frame)
			return nil
		}
	})
}

// tick is one stage clock beat: the next frame, and the next state once this one went through its frames. The stage is drawn again only
// when the state changed or a text-block frame changed its rows, so a kitty or positional look's frame costs only the picture's own
// bytes. A state with nothing to draw is skipped. A stage out of view, on another workspace or behind a zoomed window, costs nothing
// until it is back.
func (s *stage) tick(gen int) tea.Cmd {
	if gen != s.gen || s.closed {
		return nil
	}
	next := func() tea.Cmd { return s.tick(gen) }
	if s.kit.WM.WorkspaceOf(s) != s.kit.WM.Active() || s.kit.WM.Covered(s) || s.kit.WM.HasOverlay() {
		return tui.After(s.kit.Env.Ctx, idling, next)
	}
	redraw := false
	l := s.looks[s.states[s.at]]
	s.frame++
	if s.frame >= l.count() {
		s.frame = 0
		if s.loops++; s.loops >= stageLoops || l.count() <= 1 {
			s.at, s.loops, redraw = (s.at+1)%len(s.states), 0, true
		}
	}
	if s.looks[s.states[s.at]].show(s.frame) {
		redraw = true
	}
	cmds := []tea.Cmd{s.remake(), tui.After(s.kit.Env.Ctx, pet.Frame, next)}
	if redraw {
		cmds = append(cmds, s.kit.WM.Touch(s))
	}
	return tea.Batch(cmds...)
}

func (s *stage) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.ClosedMsg:
		s.closed = true
		s.gen++
		release(s.looks)
		s.looks = nil
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir != 0 {
			if s.turns == nil {
				s.turns = wheel.New()
			}
			if step := s.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now()); step != 0 {
				s.scroll.Scroll(step)
			}
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			s.scroll.Press(msg.X, msg.Y)
		}
	case tea.MouseMotionMsg:
		s.scroll.Drag(msg.Y, msg.Button != tea.MouseNone)
	case tea.MouseReleaseMsg:
		s.scroll.Release()
	}
	return s, nil
}

// Grabs reports whether a press on the cell grabs the thumb on the stage's scrollbar, so the drag moves the thumb.
func (s *stage) Grabs(x, y int) bool { return s.scroll.Grabs(x, y) }

// Hover lights the part of the stage's scrollbar under the pointer, and reports whether that changed.
func (s *stage) Hover(x, y int) bool { return s.scroll.Hover(x, y) }

// View returns the stage's state with its frame count, the pet in the middle, and its drawing method, a block apart each. Nothing in it
// changes from frame to frame, so a frame never draws the stage again. The words start at space.Lead and wrap short of the scrollbar's
// rail, like a pane's text. The pet takes its look's block of cells, shrunk to the room the words leave so it is never cut, and the block
// is the same for every state, so the pet holds still as the states change. A stage too narrow for a column of words past space.Lead sets
// them at its first column. Rows that run past a short window scroll beside the scrollbar in the rail. A stage still reading shows the kit's
// loading spinner, and one that failed shows the kit's static failed text, both centered like a list's empty text.
func (s *stage) View(w, h int) string {
	t := s.kit.Env.Theme
	lead, text := strings.Repeat(" ", space.Lead), w-space.Lead-space.Rail
	if text < 1 {
		lead, text = "", max(w-space.Rail, 1)
	}
	switch {
	case s.err != nil:
		s.scroll.Hide()
		return cards.EmptyView(w, h, tui.Waiting(true, s.err, ""), t)
	case s.looks == nil:
		s.scroll.Hide()
		return cards.LoadingView(w, h, s.since, t)
	}
	state := s.states[s.at]
	l := s.looks[state]
	words := func(said string) []string {
		parts := strings.Split(render.Wrap(said, text), "\n")
		for i, part := range parts {
			parts[i] = lead + part
		}
		return parts
	}
	head := words(render.Heading(stageWords[state], t) + render.Dim(" · "+strs.Count(l.count(), "frame"), t))
	foot := words(render.Dim("Drawn with "+s.c.wayWords(s.c.pageMode())+".", t))
	lines := append(head, make([]string, space.Gap)...)
	cols, rows := min(l.cols, text), min(l.rows, h-len(head)-len(foot)-2*space.Gap)
	if cols > 0 && rows > 0 && s.c.pictured(t) {
		pad := lead + strings.Repeat(" ", (text-cols)/2)
		for _, row := range l.block(cols, rows, t.Surface) {
			lines = append(lines, pad+row)
		}
		lines = append(lines, make([]string, space.Gap)...)
	}
	lines = append(lines, foot...)
	if w < render.ScrollbarWidth {
		return strings.Join(s.scroll.Bare(lines, 0, 0, w, h), "\n")
	}
	return strings.Join(s.scroll.Lay(lines, 0, 0, w, h, "", "", nil, t), "\n")
}
