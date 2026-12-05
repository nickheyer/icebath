package cards

import (
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Steps is one job in steps under its own title. Each step is a form or a pick list that replaces the step before it. A hub reads the
// visible step as its top view, and going back from a step shows the step before it unchanged.
type Steps struct {
	title string
	steps []wm.Card
}

// The steps answer these window manager interfaces through the visible step.
var _ interface {
	wm.Card
	wm.Contexter
	wm.Hinter
	wm.Statuser
	wm.Cursorer
	wm.Raw
	wm.Typer
	wm.Answerer
	wm.Grabber
	wm.Hoverer
	wm.Wheeler
	wm.Selectable
	wm.Animator
	wm.Waker
	Closer
	Fitted
} = (*Steps)(nil)

// NewSteps returns a job's steps under the job's title, with no step yet.
func NewSteps(title string) *Steps { return &Steps{title: title} }

func (s *Steps) Title() string    { return s.title }
func (s *Steps) Init() tea.Cmd    { return nil }
func (s *Steps) Selectable() bool { return true }

// Step returns the visible step, and nil before the first step.
func (s *Steps) Step() wm.Card {
	if len(s.steps) == 0 {
		return nil
	}
	return s.steps[len(s.steps)-1]
}

// Len returns the number of steps shown so far, including the visible step.
func (s *Steps) Len() int { return len(s.steps) }

// Next shows a step after the visible step, which waits unchanged until the user comes back to it.
func (s *Steps) Next(step wm.Card) tea.Cmd {
	var cmds []tea.Cmd
	if before := s.Step(); before != nil {
		hoverOf(before, -1, -1)
		cmds = append(cmds, s.send(before, wm.FocusMsg{}))
	}
	s.steps = append(s.steps, step)
	return tea.Batch(append(cmds, step.Init(), s.send(step, wm.FocusMsg{Focused: true}))...)
}

// back closes the visible step permanently and shows the step before it. It returns false on the first step, which closes with the steps.
func (s *Steps) back() (tea.Cmd, bool) {
	if len(s.steps) < 2 {
		return nil, false
	}
	gone := s.Step()
	s.steps = s.steps[:len(s.steps)-1]
	return tea.Batch(s.send(gone, wm.FocusMsg{}), closed(gone), s.send(s.Step(), wm.FocusMsg{Focused: true})), true
}

// send passes a message to a step and puts the card that the step returns in the step's place.
func (s *Steps) send(step wm.Card, msg tea.Msg) tea.Cmd {
	next, cmd := step.Update(msg)
	if i := slices.Index(s.steps, step); i >= 0 && next != nil {
		s.steps[i] = next
	}
	return cmd
}

func (s *Steps) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if addressed, ok := msg.(wm.Addressed); ok {
		if i := slices.Index(s.steps, addressed.Addressee()); i >= 0 {
			return s, s.send(s.steps[i], msg)
		}
	}
	if step := s.Step(); step != nil {
		return s, s.send(step, msg)
	}
	return s, nil
}

// Closed tells every step that the job left its hub.
func (s *Steps) Closed() tea.Cmd {
	var cmds []tea.Cmd
	for _, step := range s.steps {
		cmds = append(cmds, closed(step))
	}
	return tea.Batch(cmds...)
}

func (s *Steps) View(w, h int) string {
	if step := s.Step(); step != nil {
		return step.View(w, h)
	}
	return ""
}

func (s *Steps) Contexts() []string {
	if c, ok := s.Step().(wm.Contexter); ok {
		return c.Contexts()
	}
	return nil
}

func (s *Steps) Hints() []wm.Hint {
	if c, ok := s.Step().(wm.Hinter); ok {
		return c.Hints()
	}
	return nil
}

func (s *Steps) Status() string {
	if c, ok := s.Step().(wm.Statuser); ok {
		return c.Status()
	}
	return ""
}

func (s *Steps) Cursor() *tea.Cursor {
	if c, ok := s.Step().(wm.Cursorer); ok {
		return c.Cursor()
	}
	return nil
}

func (s *Steps) Raw() bool {
	r, ok := s.Step().(wm.Raw)
	return ok && r.Raw()
}

// Typing reports whether letters and numbers typed now go into the visible step's text (wm.Typer). It reports false before the first
// step.
func (s *Steps) Typing() bool {
	step := s.Step()
	return step != nil && wm.TakesText(step)
}

func (s *Steps) Answers(action string) bool {
	a, ok := s.Step().(wm.Answerer)
	return !ok || a.Answers(action)
}

// Grabs reports whether a press at the cell grabs a control in the visible step, such as its scrollbar's thumb.
func (s *Steps) Grabs(x, y int) bool {
	g, ok := s.Step().(wm.Grabber)
	return ok && g.Grabs(x, y)
}

// Hover passes the pointer to the visible step and reports whether its look changed.
func (s *Steps) Hover(x, y int) bool { return hoverOf(s.Step(), x, y) }

// Wheels reports whether a wheel turn at the cell scrolls one of the visible step's panes.
func (s *Steps) Wheels(x, y int) bool { return wheelsOf(s.Step(), x, y) }

// Tracks reports whether the visible step follows every pointer move.
func (s *Steps) Tracks() bool { return tracksAll(s.Step()) }

// Animate steps the visible step's motion, such as a loading page's spinner.
func (s *Steps) Animate(dt float64) bool {
	a, ok := s.Step().(wm.Animator)
	return ok && a.Animate(dt)
}

// Awake keeps the frames coming while the visible step moves.
func (s *Steps) Awake() bool {
	w, ok := s.Step().(wm.Waker)
	return ok && w.Awake()
}

// Rows returns the tallest step's row count, so the hub holds still from step to step.
func (s *Steps) Rows(w int) int {
	n := 0
	for _, step := range s.steps {
		if f, ok := step.(Fitted); ok {
			n = max(n, f.Rows(w))
		}
	}
	return n
}
