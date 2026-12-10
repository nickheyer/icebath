package app

import (
	"cmp"
	"context"
	"image/color"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/protobuf/proto"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Provides the background-process dock for session windows
type docks struct{}

func (docks) Views() []toolsapp.View { return nil }

// Registers the background process dock across all sessions in a conversation's lineage, retaining ended processes until their TTL expires
func (docks) Docks(conn *connect.Client) []toolsapp.Dock {
	service := terminalv1connect.NewProcessServiceClient(conn)
	kept := &seen{ended: map[string]endedProcess{}}
	return []toolsapp.Dock{{Screen: "processes", Load: func(ctx context.Context, profile string, sessions []string) (toolsapp.Docked, error) {
		var listed []*terminalv1.Process
		for _, session := range sessions {
			response, err := service.List(ctx, &terminalv1.ListRequest{SessionId: session, Profile: profile})
			if err != nil {
				return nil, err
			}
			listed = append(listed, response.GetProcesses()...)
		}
		now := time.Now()
		return listedAt(kept.with(sessions, listed, now), now), nil
	}}}
}

// Tracks recently ended processes across dock refreshes until their TTL expires
type seen struct {
	mu    sync.Mutex
	ended map[string]endedProcess
}

// Snapshot of an ended process and its exit timestamp
type endedProcess struct {
	process *terminalv1.Process
	at      time.Time
}

const (
	// Keep cleanly exited processes visible briefly in the live dock before pruning
	endedCleanTTL = 45 * time.Second
	// Keep failed processes visible longer in the live dock before pruning
	endedFailTTL = 5 * time.Minute
)

func endedTTL(p *terminalv1.Process) time.Duration {
	if status(p) == failed {
		return endedFailTTL
	}
	return endedCleanTTL
}

// Returns running processes plus recently ended processes within their dock TTL, pruning expired entries
func (s *seen) with(sessions []string, listed []*terminalv1.Process, now time.Time) []*terminalv1.Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	shown := make(map[string]bool, len(listed))
	out := make([]*terminalv1.Process, 0, len(listed))
	for _, p := range listed {
		shown[p.GetId()] = true
		if status(p) == running {
			out = append(out, p)
			continue
		}
		age := time.Duration(p.GetSinceExitSeconds()) * time.Second
		if age > endedTTL(p) {
			delete(s.ended, p.GetId())
			continue
		}
		s.ended[p.GetId()] = endedProcess{process: p, at: now.Add(-age)}
		out = append(out, p)
	}
	for id, kept := range s.ended {
		age := now.Sub(kept.at)
		if age > endedTTL(kept.process) {
			delete(s.ended, id)
			continue
		}
		if shown[id] || !slices.Contains(sessions, kept.process.GetSessionId()) {
			continue
		}
		again := proto.Clone(kept.process).(*terminalv1.Process)
		again.SinceExitSeconds = int64(max(age, 0) / time.Second)
		out = append(out, again)
	}
	return out
}

// Snapshot of background processes for a window's sessions, with a cached render pass
type processes struct {
	list  []row
	at    time.Time
	drawn dockShot
}

// Cached dock render output keyed by width, theme, fold state, and whole elapsed seconds
type dockShot struct {
	ok          bool
	width       int
	look        theme.ID
	folded      bool
	passed      time.Duration
	head, items []string
}

// Display metadata for a single background process in the dock
type row struct {
	process *terminalv1.Process
	command string
	status  standing
	last    string
	elapsed time.Duration
	ended   time.Time
}

// Converts listed processes into sorted dock rows (running by longest uptime first, then ended by most recent)
func listedAt(list []*terminalv1.Process, at time.Time) *processes {
	rows := make([]row, 0, len(list))
	for _, process := range list {
		r := row{process: process, command: cmp.Or(plain(process.GetCommand()), "Background process"), status: status(process),
			last: lastOutput(process.GetOutputTail()), elapsed: time.Duration(process.GetUptimeSeconds()) * time.Second}
		if r.status != running {
			r.ended = at.Add(-time.Duration(process.GetSinceExitSeconds()) * time.Second)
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
		return b.ended.Compare(a.ended)
	})
	return &processes{list: rows, at: at}
}

// Clones process rows and advances running process uptimes by passed
func (p *processes) rows(passed time.Duration) []row {
	rows := slices.Clone(p.list)
	for i := range rows {
		if rows[i].status == running {
			rows[i].elapsed += passed
		}
	}
	return rows
}

// Reports whether any running or recently ended process remains in the dock
func (p *processes) Live(time.Time) bool {
	return len(p.list) > 0
}

// Formats a process's running duration and last output, or its exit status and timestamp
func (r row) activity() string {
	if r.status == running {
		said := "running for " + render.Clock(r.elapsed)
		if r.last != "" {
			said += ", last output: " + r.last
		}
		return said
	}
	return strs.Lower(endedAt(r.process, r.ended))
}

// Returns the dock header and wrapped item rows, caching renders per width, theme, fold state, and second
func (p *processes) Rows(width int, now time.Time, t theme.Theme, folded bool) (head, items []string) {
	passed := max(now.Sub(p.at), 0).Truncate(time.Second)
	if s := &p.drawn; s.ok && s.width == width && s.look == t.ID() && s.folded == folded && s.passed == passed {
		return s.head, s.items
	}
	head, items = p.draw(p.rows(passed), width, t, folded)
	p.drawn = dockShot{ok: true, width: width, look: t.ID(), folded: folded, passed: passed, head: head, items: items}
	return head, items
}

// Renders the dock header and indented process rows wrapped to width
func (p *processes) draw(rows []row, width int, t theme.Theme, folded bool) (head, items []string) {
	if len(rows) == 0 {
		return nil, nil
	}
	live, bad := 0, 0
	for _, r := range rows {
		switch r.status {
		case running:
			live++
		case failed:
			bad++
		}
	}
	var counts []string
	if live > 0 {
		counts = append(counts, strconv.Itoa(live)+" running")
	}
	if over := len(rows) - live; over > 0 {
		counts = append(counts, strconv.Itoa(over)+" ended")
	}
	// Align header text at space.Lead and indent process rows underneath, dropping leading marks on ultra-narrow docks
	cols, marked := width-space.Lead, true
	if cols < 1 {
		cols, marked = max(width, 1), false
	}
	countText := strings.Join(counts, ", ")
	summary := "Background processes: " + countText
	tail := ""
	if folded {
		// Append the first command only when the collapsed header still fits on one line
		if with := summary + sep + strs.Line(rows[0].command); ansi.StringWidth(with) <= cols {
			tail = sep + strs.Line(rows[0].command)
		}
	}
	headed := func(mark string) []string {
		if !marked {
			mark = ""
		}
		switch {
		case live > 0:
			cool := func(part string) string { return render.Cool(part, t) }
			if mark != "" {
				mark = cool(mark)
			}
			return hang(mark, summary+tail, width, cool)
		case bad > 0:
			alarm := lipgloss.NewStyle().Foreground(t.Alarm).Bold(true)
			if mark != "" {
				mark = render.Bad(mark, t)
			}
			return hang(mark, summary+tail, width, func(part string) string { return alarm.Render(part) })
		default:
			if mark != "" {
				mark = render.Dim(mark, t)
			}
			text := render.Heading("Background processes", t) + render.Dim(": "+countText+tail, t)
			return hang(mark, text, width, func(part string) string { return part })
		}
	}
	if folded {
		return headed(t.Glyphs.Bullet), nil
	}
	nest, room := strings.Repeat(" ", space.Lead), cols
	if !marked {
		nest, room = "", max(width, 1)
	}
	for _, r := range rows {
		for _, text := range line(r, room, t) {
			items = append(items, nest+text)
		}
	}
	return headed(t.Glyphs.Down), items
}

// Separator between dock row segments
const sep = " · "

// Wraps text to cols with a hanging indent aligned at space.Lead when mark is non-empty
func hang(mark, text string, cols int, paint func(string) string) []string {
	lead := ""
	if mark != "" {
		lead = mark + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(mark), 1))
	}
	width := ansi.StringWidth(lead)
	if cols-width < 1 {
		lead, width = "", 0
	}
	parts := strings.Split(render.Wrap(text, max(cols-width, 1)), "\n")
	for i, part := range parts {
		if i == 0 {
			parts[i] = lead + paint(part)
			continue
		}
		parts[i] = strings.Repeat(" ", width) + paint(part)
	}
	return parts
}

// Formats a single process row wrapped to cols with its status glyph
func line(r row, cols int, t theme.Theme) []string {
	glyph, tone := glyph(r.status, t)
	ink := func(text string, c color.Color) string { return lipgloss.NewStyle().Foreground(c).Render(text) }
	return hang(ink(glyph, tone), ink(strs.Line(r.command), t.Text)+ink(sep+r.activity(), t.TextDim), cols, func(part string) string { return part })
}

// Returns the theme glyph and color for a process status
func glyph(state standing, t theme.Theme) (string, color.Color) {
	switch state {
	case running:
		return t.Glyphs.Shell, t.Accent
	case done:
		return t.Glyphs.Success, t.Alive
	case failed:
		return t.Glyphs.Fail, t.Alarm
	case killed:
		return t.Glyphs.Kill, t.Pulse
	}
	return t.Glyphs.Info, t.TextDim
}
