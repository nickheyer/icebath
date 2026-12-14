// Package browse implements the interactive full-screen session picker for `icebath sessions browse`.
package browse

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	xterm "github.com/charmbracelet/x/term"

	"github.com/nickheyer/icebath/v2/internal/cli"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// Picker implements the full-screen interactive session picker for `icebath sessions browse`.
type Picker struct{}

// Pick launches the full-screen session picker on attended terminals with measurable dimensions, returning false otherwise.
func (Picker) Pick(console *cli.Console, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error) (string, bool) {
	return (Picker{}).PickSession(console.Context(), console.Attended(), sessions, remove)
}

// PickSession launches the full-screen session picker on attended terminals with measurable dimensions, returning false otherwise.
func (Picker) PickSession(ctx context.Context, attended bool, sessions []*sessionsv1.Session, remove func(session *sessionsv1.Session) error) (string, bool) {
	if !attended {
		return "", false
	}
	width, height, err := xterm.GetSize(os.Stdout.Fd())
	if err != nil {
		return "", false
	}
	list := &picker{all: sessions, rows: sessions, width: width, height: height, reveal: true, remove: remove, language: lang.Of(ctx),
		theme: theme.Blackwall()}
	result, err := tea.NewProgram(list, tea.WithContext(ctx)).Run()
	switch {
	case ctx.Err() != nil:
		return "", true
	case err != nil:
		return "", false
	}
	return result.(*picker).chosen, true
}

// picker renders and handles input for the interactive session list.
type picker struct {
	all, rows     []*sessionsv1.Session
	cursor, top   int
	reveal        bool
	filter        string
	filtering     bool
	confirming    string
	flash         string
	width, height int
	chosen        string
	remove        func(session *sessionsv1.Session) error
	// language formats delete failure messages.
	language *lang.Language
	turns    *wheel.Wheel
	grip     render.Grip
	side     render.Scrolled
	theme    theme.Theme
}

// listTop is the starting row index below the header, column titles, and spacer line.
const listTop = 3

func (p *picker) visible() int { return max(p.height-5, 1) }

func (p *picker) railed() bool {
	return p.width >= render.ScrollbarWidth && len(p.rows) > p.visible()
}

func (p *picker) rail() render.Scrollbar {
	vis := p.visible()
	return p.grip.On(render.Scrollbar{Height: vis, Total: len(p.rows), Offset: p.top, Visible: vis})
}

func (p *picker) scrollTo(top int) {
	p.top = min(max(top, 0), max(len(p.rows)-p.visible(), 0))
	p.reveal = false
}

func (p *picker) Init() tea.Cmd { return nil }

// refilter filters sessions against displayed title, preview, ID, and source fields.
func (p *picker) refilter() {
	p.rows = nil
	needle := strings.ToLower(p.filter)
	for _, s := range p.all {
		haystack := strings.ToLower(sessionscli.Title(s) + " " + sessionscli.Preview(s) + " " + sessionscli.ID(s) + " " + sessionscli.From(s))
		if needle == "" || strings.Contains(haystack, needle) {
			p.rows = append(p.rows, s)
		}
	}
	p.cursor = min(p.cursor, max(len(p.rows)-1, 0))
	p.reveal = true
}

// removed carries the outcome of an asynchronous session deletion.
type removed struct {
	id  string
	err error
}

func (p *picker) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		p.width, p.height = msg.Width, msg.Height
	case removed:
		if msg.err != nil {
			// Collapse and sanitize error text because the footer is single-line and may quote stored session metadata.
			p.flash = "Failed to delete session. " + strs.Sentence(strs.Line(term.SanitizeDisplay(rpcerr.In(p.language, msg.err))))
			break
		}
		p.flash = "Session deleted."
		p.all = slices.DeleteFunc(p.all, func(s *sessionsv1.Session) bool { return s.GetId() == msg.id })
		p.refilter()
		if len(p.all) == 0 {
			return p, tea.Quit
		}
	case tea.MouseWheelMsg:
		dir := 0
		switch msg.Button {
		case tea.MouseWheelUp:
			dir = -1
		case tea.MouseWheelDown:
			dir = 1
		}
		if dir == 0 {
			return p, nil
		}
		if p.turns == nil {
			p.turns = wheel.New()
		}
		if step := p.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now()); step != 0 {
			p.scrollTo(p.top + step)
		}
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			break
		}
		vis := p.visible()
		row := msg.Y - listTop
		if p.railed() && msg.X >= p.width-space.Rail && row >= 0 && row < vis {
			switch hit, top := p.grip.Press(p.rail(), row); hit {
			case render.ScrollPageUp:
				p.scrollTo(p.top - max(vis-1, 1))
			case render.ScrollPageDown:
				p.scrollTo(p.top + max(vis-1, 1))
			case render.ScrollJump:
				p.scrollTo(top)
			}
			break
		}
		if row >= 0 && row < vis {
			idx := p.top + row
			if idx >= 0 && idx < len(p.rows) {
				if idx == p.cursor {
					p.chosen = p.rows[p.cursor].GetId()
					return p, tea.Quit
				}
				p.cursor = idx
				p.reveal = true
			}
		}
	case tea.MouseMotionMsg:
		vis := p.visible()
		row := msg.Y - listTop
		if top, held := p.grip.Drag(p.rail(), row, msg.Button == tea.MouseLeft); held {
			p.scrollTo(top)
			break
		}
		on := p.railed() && msg.X >= p.width-space.Rail && row >= 0 && row < vis
		p.grip.Hover(p.rail(), row, on)
	case tea.MouseReleaseMsg:
		p.grip.Release()
	case tea.PasteMsg:
		if p.confirming != "" {
			break
		}
		if text := cleanInput(msg.Content, true); text != "" {
			p.filter += text
			p.filtering = true
			p.refilter()
		}
	case tea.KeyPressMsg:
		key := msg.String()
		p.flash = ""
		if p.confirming != "" {
			id := p.confirming
			p.confirming = ""
			if key == "y" || key == "Y" {
				if at := slices.IndexFunc(p.all, func(s *sessionsv1.Session) bool { return s.GetId() == id }); at >= 0 {
					session := p.all[at]
					p.flash = "Deleting the session..."
					return p, func() tea.Msg { return removed{id: session.GetId(), err: p.remove(session)} }
				}
			}
			break
		}
		switch {
		case key == "up":
			if len(p.rows) > 0 {
				p.cursor = (p.cursor - 1 + len(p.rows)) % len(p.rows)
				p.reveal = true
			}
		case key == "down":
			if len(p.rows) > 0 {
				p.cursor = (p.cursor + 1) % len(p.rows)
				p.reveal = true
			}
		case key == "pgup":
			if len(p.rows) > 0 {
				p.cursor = max(p.cursor-max(p.visible()-1, 1), 0)
				p.reveal = true
			}
		case key == "pgdown":
			if len(p.rows) > 0 {
				p.cursor = min(p.cursor+max(p.visible()-1, 1), len(p.rows)-1)
				p.reveal = true
			}
		case key == "enter":
			if len(p.rows) > 0 {
				p.chosen = p.rows[p.cursor].GetId()
			}
			return p, tea.Quit
		case key == "esc":
			if p.filter != "" {
				p.filter, p.filtering = "", false
				p.refilter()
				break
			}
			return p, tea.Quit
		case key == "backspace":
			if p.filter != "" {
				_, size := utf8.DecodeLastRuneInString(p.filter)
				p.filter = p.filter[:len(p.filter)-size]
				p.filtering = p.filter != ""
				p.refilter()
			}
		case key == "q" && p.filter == "":
			return p, tea.Quit
		case key == "d" && p.filter == "" && len(p.rows) > 0:
			p.confirming = p.rows[p.cursor].GetId()
		case key == "ctrl+c":
			return p, tea.Quit
		case msg.Text != "":
			if text := cleanInput(msg.Text, false); text != "" {
				p.filter += text
				p.filtering = true
				p.refilter()
			}
		}
	}
	return p, nil
}

func (p *picker) View() tea.View {
	if p.width < 40 || p.height < 5 {
		view := tea.NewView("The terminal is too small to show the list. Make it larger.")
		view.AltScreen = true
		view.MouseMode = tea.MouseModeCellMotion
		return view
	}

	visible := p.visible()
	railed := p.railed()
	contentW := p.width
	if railed {
		contentW = p.width - space.Rail
	} else {
		p.grip.Drop()
	}
	var lines []string
	if p.filtering {
		lines = append(lines, cli.Painted("  Your sessions, searching for: "+p.filter+"█", cli.Bold, cli.Cyan))
	} else {
		lines = append(lines, cli.Painted("  Your sessions. Type to search.", cli.Bold, cli.Yellow))
	}
	name := max(20, contentW-66)
	lines = append(lines, cli.Painted("   "+cli.Pad("Title", name)+"  "+cli.Pad("Status", 7)+"  "+padLeft("Messages", 8)+"  "+cli.Pad("Last used", 14)+"  "+
		cli.Pad("Source", 6)+" ID", cli.Dim), "")
	if p.reveal {
		if p.cursor < p.top {
			p.top = p.cursor
		}
		if p.cursor >= p.top+visible {
			p.top = p.cursor - visible + 1
		}
	}
	p.top = min(max(p.top, 0), max(len(p.rows)-visible, 0))
	var body []string
	if len(p.rows) == 0 {
		body = append(body, "  No sessions match \""+p.filter+"\". Press Esc to clear search.")
	}
	colors := map[string]string{"complete": cli.Green, "interrupted": cli.Yellow, "error": cli.Red, "empty": cli.Gray}
	for i := p.top; i < min(len(p.rows), p.top+visible); i++ {
		s := p.rows[i]
		tag := sessionscli.Status(s)
		cells := cli.Pad(strs.Clip(sessionscli.Label(s), max(name-3, 1)), name) + "  "
		tail := "  " + padLeft(strs.Number(float64(s.GetMessages())), 8) + "  " + cli.Pad(sessionscli.Used(s), 14) + "  " +
			cli.Pad(strs.Clip(sessionscli.From(s), 3), 6) + " " + strs.Head(sessionscli.ID(s), 18)
		if i == p.cursor {
			body = append(body, cli.Painted(" ▍ "+cells+cli.Pad(tag, 7)+tail, cli.Bold, cli.Green))
		} else {
			body = append(body, "   "+cells+cli.Painted(cli.Pad(tag, 7), cmp.Or(colors[s.GetStatus()], cli.Reset))+tail)
		}
	}
	for len(body) < visible {
		body = append(body, "")
	}
	if railed {
		for i, line := range body {
			body[i] = ansi.Truncate(line, contentW, "")
		}
		body = p.side.Lay(p.rail(), body, p.width, p.theme)
	}
	lines = append(lines, body...)
	for len(lines) < p.height-1 {
		lines = append(lines, "")
	}
	footer := "  " + strs.Number(float64(min(p.cursor+1, len(p.rows)))) + " of " + strs.Count(len(p.rows), "session")
	if len(p.rows) != len(p.all) {
		footer += ", out of " + strs.Number(float64(len(p.all)))
	}
	if !p.filtering {
		footer += "   Open enter  Move ↑↓  Delete d  Close esc"
	} else {
		footer += "   Open enter  Move ↑↓  Clear search esc"
	}
	var target *sessionsv1.Session
	if p.confirming != "" {
		if at := slices.IndexFunc(p.all, func(s *sessionsv1.Session) bool { return s.GetId() == p.confirming }); at >= 0 {
			target = p.all[at]
		} else {
			p.confirming = ""
		}
	}
	switch {
	case target != nil:
		footer = cli.Painted(fmt.Sprintf("  Delete \"%s\"? This history cannot be recovered. [y/N]", strs.Clip(sessionscli.Label(target), 40)),
			cli.Bold, cli.Red)
	case p.flash != "":
		footer = "  " + p.flash
	}
	lines = append(lines, footer)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, p.width, "")
	}
	view := tea.NewView(strings.Join(lines, "\n"))
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	return view
}

// cleanInput strips terminal control sequences and keeps printable UTF-8 runes for the single-line search filter.
func cleanInput(raw string, collapse bool) string {
	cleaned := term.StripToolMetadata(term.SanitizeDisplay(raw))
	if collapse {
		cleaned = strs.Line(cleaned)
	}
	var out strings.Builder
	for _, r := range cleaned {
		if unicode.IsPrint(r) {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// padLeft pads text on the left with spaces to width.
func padLeft(text string, width int) string {
	return strings.Repeat(" ", max(width-cli.Width(text), 0)) + text
}
