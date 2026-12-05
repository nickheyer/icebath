package app

import (
	"cmp"
	"context"
	"image/color"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// How long a process that ended stays in the dock
const retain = 60 * time.Second

// Docks the session's background processes in its windows
type docks struct{}

func (docks) Views() []toolsapp.View { return nil }

func (docks) Docks(conn *connect.Client) []toolsapp.Dock {
	service := terminalv1connect.NewProcessServiceClient(conn)
	return []toolsapp.Dock{{Load: func(ctx context.Context, profile, session string) (toolsapp.Docked, error) {
		response, err := service.List(ctx, &terminalv1.ListRequest{SessionId: session, Profile: profile})
		if err != nil {
			return nil, err
		}
		return listed(response.GetProcesses(), time.Now()), nil
	}}}
}

// Background processes of a session as they were listed at a moment, each read once into what its row shows, and the rows as last drawn
type processes struct {
	list  []row
	at    time.Time
	drawn dockShot
}

// Rows of the dock as last drawn and what they were drawn for: the size, the look, whether folded and the whole seconds passed since the
// processes were listed, which are all that the times they say change with
type dockShot struct {
	ok           bool
	width, limit int
	look         theme.ID
	folded       bool
	passed       time.Duration
	rows         []string
}

// One process of the dock: its command, how it stands, what it said last, how long it ran and since when it ended
type row struct {
	process *terminalv1.Process
	command string
	status  standing
	last    string
	elapsed time.Duration
	since   time.Duration
}

// The processes as listed, read off the UI loop into what their rows show, in the order the dock shows them: running ones first, the
// longest running first, then those that ended, the latest to end first. Their times are as listed, which the dock counts on from there
func listed(list []*terminalv1.Process, at time.Time) *processes {
	rows := make([]row, 0, len(list))
	for _, process := range list {
		r := row{process: process, command: cmp.Or(strs.Line(process.GetCommand()), "Background process"), status: status(process),
			last: strs.Line(strs.Last(process.GetOutputTail())), elapsed: time.Duration(process.GetUptimeSeconds()) * time.Second}
		if r.status != running {
			r.since = time.Duration(process.GetSinceExitSeconds()) * time.Second
		}
		rows = append(rows, r)
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		if (a.status == running) != (b.status == running) {
			if a.status == running {
				return -1
			}
			return 1
		}
		if a.status == running {
			return cmp.Compare(b.elapsed, a.elapsed)
		}
		return cmp.Compare(a.since, b.since)
	})
	return &processes{list: rows, at: at}
}

// Rows of the processes running and of those that ended within the retain window, the time passed since they were listed counted on
func (p *processes) rows(passed time.Duration) []row {
	var rows []row
	for _, r := range p.list {
		if r.status == running {
			r.elapsed += passed
		} else if r.since += passed; r.since > retain {
			continue
		}
		rows = append(rows, r)
	}
	return rows
}

func (p *processes) Live(now time.Time) bool {
	passed := max(now.Sub(p.at), 0)
	return slices.ContainsFunc(p.list, func(r row) bool { return r.status == running || r.since+passed <= retain })
}

// What a process is doing, or how it ended: "running for 3 minutes, last said: ready on :3000", "ended 12 seconds ago with exit code 0"
func (r row) activity() string {
	if r.status == running {
		said := "running for " + strs.Rounded(r.elapsed)
		if r.last != "" {
			said += ", last said: " + r.last
		}
		return said
	}
	return strs.Lower(ended(r.process, r.since))
}

// Head of the processes and a row for each, or one line folded: how many run or ended and what the first is doing. A window asks on every
// frame, so the rows are drawn again only once the size, the look or the fold changed, or a second went by that the times count
func (p *processes) Rows(width, limit int, now time.Time, t theme.Theme, folded bool) []string {
	passed := max(now.Sub(p.at), 0).Truncate(time.Second)
	if s := &p.drawn; s.ok && s.width == width && s.limit == limit && s.look == t.ID() && s.folded == folded && s.passed == passed {
		return s.rows
	}
	p.drawn = dockShot{ok: true, width: width, limit: limit, look: t.ID(), folded: folded, passed: passed,
		rows: p.draw(p.rows(passed), width, limit, t, folded)}
	return p.drawn.rows
}

// Head of the rows and a row for each, or one line folded
func (p *processes) draw(rows []row, width, limit int, t theme.Theme, folded bool) []string {
	if len(rows) == 0 {
		return nil
	}
	live := 0
	for _, r := range rows {
		if r.status == running {
			live++
		}
	}
	var counts []string
	if live > 0 {
		counts = append(counts, strconv.Itoa(live)+" running")
	}
	if over := len(rows) - live; over > 0 {
		counts = append(counts, strconv.Itoa(over)+" ended")
	}
	// Each row has its mark in the mark column and its words at space.Lead, as every row above a session's prompt does
	cols := max(width-space.Lead, 8)
	accent := lipgloss.NewStyle().Foreground(t.Accent).Bold(true)
	head := func(mark, text string) string {
		return accent.Render(mark) + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(mark), 1)) + accent.Render(render.Truncate(text, cols, t))
	}
	if folded {
		summary := "Background processes: " + strings.Join(counts, ", ")
		if room := cols - ansi.StringWidth(summary) - 3; room >= 12 {
			summary += " · " + render.Truncate(strs.Line(rows[0].command), room, t)
		}
		return []string{head("▸", summary)}
	}
	shown := rows
	if limit > 0 && len(rows) > limit {
		shown = rows[:limit]
	}
	text := "Background processes: " + strings.Join(counts, ", ")
	if hidden := len(rows) - len(shown); hidden > 0 {
		text += ", " + strconv.Itoa(hidden) + " more"
	}
	out := []string{head("▾", text)}
	for _, r := range shown {
		out = append(out, line(r, cols, t))
	}
	return out
}

// One process as its glyph in the mark column, then its command and activity at space.Lead in the columns given
func line(r row, cols int, t theme.Theme) string {
	glyph, tone := glyph(r.status, t)
	activity := r.activity()
	command := render.Truncate(strs.Line(r.command), max(8, cols-ansi.StringWidth(activity)-3), t)
	ink := func(text string, c color.Color) string { return lipgloss.NewStyle().Foreground(c).Render(text) }
	return ink(glyph, tone) + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(glyph), 1)) +
		render.Truncate(ink(command, t.Text)+ink(" · "+activity, t.TextDim), cols, t)
}

// Glyph and color of a process's status
func glyph(state standing, t theme.Theme) (string, color.Color) {
	switch state {
	case running:
		return "⚙", t.Accent
	case done:
		return "✔", t.Alive
	case failed:
		return "✘", t.Alarm
	case killed:
		return "✘", t.Pulse
	}
	return "?", t.TextDim
}
