package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// How the last reply of a session went, in a word
var statusTags = map[string]string{"complete": "Done", "interrupted": "Stopped", "error": "Failed", "empty": "Empty"}

func addBrowse(parent *cobra.Command, at func(*cobra.Command) *run) {
	var sourceFlag string
	var limit int
	command := &cobra.Command{Use: "browse", Short: "Pick a session from a list and resume it",
		Long: "Opens a list of your sessions in this terminal, where you search them, pick one and resume it in the app. Without a " +
			"terminal, browse asks for a number instead.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r := at(cmd)
			if limit == 0 {
				limit = 500
			}
			filter := &sessionsv1.Filter{Limit: int32(limit), Source: sourceFlag, Status: true, ByStart: true}
			response, err := r.service.List(r.ctx(), &sessionsv1.ListRequest{Filter: filter})
			if err != nil {
				return err
			}
			rows := response.GetSessions()
			if len(rows) == 0 {
				r.print("No sessions yet.")
				return nil
			}
			var chosen string
			width, height, sizeErr := term.GetSize(os.Stdout.Fd())
			if term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd()) && sizeErr == nil {
				list := &picker{rows: rows, all: rows, width: width, height: height, reveal: true, theme: theme.Blackwall(), delete: func(session *sessionsv1.Session) error {
					_, err := r.service.Delete(r.ctx(), &sessionsv1.DeleteRequest{Id: session.GetId(), Profile: session.GetProfile()})
					return err
				}}
				result, err := tea.NewProgram(list, tea.WithContext(r.ctx())).Run()
				if err != nil {
					chosen = r.fallback(rows)
				} else {
					chosen = result.(*picker).chosen
				}
			} else {
				chosen = r.fallback(rows)
			}
			if chosen == "" {
				r.print("No session was opened.")
				return nil
			}
			r.print("Opening the session " + chosen + "...")
			return openApp(r.ctx(), r.conn, r.app, chosen)
		}}
	command.Flags().StringVar(&sourceFlag, "source", "", "Only sessions from this source, such as cli or telegram")
	command.Flags().IntVar(&limit, "limit", 500, "Largest number of sessions to load")
	parent.AddCommand(command)
}

// Label a session is listed by: its title, otherwise what it started with, otherwise the start of its id
func label(s *sessionsv1.Session) string {
	return cmp.Or(s.GetTitle(), cmp.Or(s.GetPreview(), strs.Head(s.GetId(), 18)))
}

func messageCount(s *sessionsv1.Session) string {
	return strs.Number(float64(s.GetMessages()))
}

// Numbered list read from the prompt, for a terminal that can't show the picker
func (r *run) fallback(rows []*sessionsv1.Session) string {
	r.print("\n  Your sessions. Type a session number to open it, or q to cancel.\n")
	var table [][]string
	for i, s := range rows {
		table = append(table, []string{strs.Number(float64(i + 1)), strs.Clip(label(s), 50), statusTags[s.GetStatus()], messageCount(s), ago(updated(s)),
			s.GetSource()})
	}
	cli.NewConsole(r.cmd).Table([]string{"Number", "Title", "Status", "Messages", "Last used", "Source"}, table)
	reader := bufio.NewReader(r.cmd.InOrStdin())
	for {
		fmt.Fprintf(r.cmd.OutOrStdout(), "\n  Session to open, from 1 to %s: ", strs.Number(float64(len(rows))))
		line, err := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if err != nil || line == "" || line == "q" || line == "quit" || line == "exit" {
			return ""
		}
		var n int
		if _, err := fmt.Sscanf(line, "%d", &n); err != nil {
			r.print("  Type a number, or q to cancel.")
			continue
		}
		if n < 1 || n > len(rows) {
			r.printf("  Pick a number from 1 to %s, or q to cancel.", strs.Number(float64(len(rows))))
			continue
		}
		return rows[n-1].GetId()
	}
}

// Full screen list of the sessions: arrows move, wheel scrolls, typing filters, enter picks, d deletes after a yes
type picker struct {
	all, rows     []*sessionsv1.Session
	cursor, top   int
	reveal        bool
	filter        string
	filtering     bool
	confirming    bool
	flash         string
	width, height int
	chosen        string
	delete        func(session *sessionsv1.Session) error
	turns         *wheel.Wheel
	grip          render.Grip
	side          render.Scrolled
	theme         theme.Theme
}

const browseListTop = 3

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

func (p *picker) refilter() {
	p.rows = nil
	needle := strings.ToLower(p.filter)
	for _, s := range p.all {
		haystack := strings.ToLower(s.GetTitle() + " " + s.GetPreview() + " " + s.GetId() + " " + s.GetSource())
		if needle == "" || strings.Contains(haystack, needle) {
			p.rows = append(p.rows, s)
		}
	}
	p.cursor = min(p.cursor, max(len(p.rows)-1, 0))
	p.reveal = true
}

// How a delete the picker asked for ended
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
			p.flash = "The session was not deleted. " + strs.Sentence(tui.Reason(msg.err))
			break
		}
		p.flash = "Deleted the session."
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
		row := msg.Y - browseListTop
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
		row := msg.Y - browseListTop
		if top, held := p.grip.Drag(p.rail(), row, msg.Button == tea.MouseLeft); held {
			p.scrollTo(top)
			break
		}
		on := p.railed() && msg.X >= p.width-space.Rail && row >= 0 && row < vis
		p.grip.Hover(p.rail(), row, on)
	case tea.MouseReleaseMsg:
		p.grip.Release()
	case tea.KeyPressMsg:
		key := msg.String()
		p.flash = ""
		if p.confirming {
			p.confirming = false
			if key == "y" || key == "Y" {
				session := p.rows[p.cursor]
				p.flash = "Deleting the session..."
				return p, func() tea.Msg { return removed{id: session.GetId(), err: p.delete(session)} }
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
				p.filter = string([]rune(p.filter)[:len([]rune(p.filter))-1])
				p.filtering = p.filter != ""
				p.refilter()
			}
		case key == "q" && p.filter == "":
			return p, tea.Quit
		case key == "d" && p.filter == "" && len(p.rows) > 0:
			p.confirming = true
		case key == "ctrl+c":
			return p, tea.Quit
		case len(msg.Text) == 1 && msg.Text[0] >= 32 && msg.Text[0] <= 126:
			p.filter += msg.Text
			p.filtering = true
			p.refilter()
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
		body = append(body, "  No session matches “"+p.filter+"”. Esc clears the search.")
	}
	colors := map[string]string{"Done": cli.Green, "Stopped": cli.Yellow, "Failed": cli.Red, "Empty": cli.Gray}
	for i := p.top; i < min(len(p.rows), p.top+visible); i++ {
		s := p.rows[i]
		tag := statusTags[s.GetStatus()]
		cells := cli.Pad(strs.Clip(label(s), max(name-3, 1)), name) + "  "
		tail := "  " + padLeft(messageCount(s), 8) + "  " + cli.Pad(ago(updated(s)), 14) + "  " + cli.Pad(strs.Clip(s.GetSource(), 3), 6) + " " +
			strs.Head(s.GetId(), 18)
		if i == p.cursor {
			body = append(body, cli.Painted(" ▍ "+cells+cli.Pad(tag, 7)+tail, cli.Bold, cli.Green))
		} else {
			body = append(body, "   "+cells+cli.Painted(cli.Pad(tag, 7), cmp.Or(colors[tag], cli.Reset))+tail)
		}
	}
	for len(body) < visible {
		body = append(body, "")
	}
	if railed {
		for i, line := range body {
			body[i] = ansi.Truncate(line, contentW, "")
		}
		t := p.theme
		if t.Name == "" {
			t = theme.Blackwall()
		}
		body = p.side.Lay(p.rail(), body, p.width, t)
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
	switch {
	case p.confirming:
		footer = cli.Painted(fmt.Sprintf("  Delete “%s”? Its history can't be brought back. [y/N]", strs.Clip(label(p.rows[p.cursor]), 40)), cli.Bold, cli.Red)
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
