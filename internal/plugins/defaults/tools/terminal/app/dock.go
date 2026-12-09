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

// Docks the session's background processes in its windows
type docks struct{}

func (docks) Views() []toolsapp.View { return nil }

// Docks returns the background process dock for a window's conversation. It lists the processes from every session that the conversation
// went through, so the processes started before a compression continued the conversation in a new session stay in its dock. Every process
// that ended stays in the dock until its dock TTL passes (seen), even when the server stops listing it (I2).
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

// seen has every process a dock saw end, by its id, with the session that started it and the moment it ended, until its dock TTL passes.
// It is read and written off the UI loop by every window's dock reading.
type seen struct {
	mu    sync.Mutex
	ended map[string]endedProcess
}

// endedProcess is an ended process from a dock's last listing, and the moment it ended.
type endedProcess struct {
	process *terminalv1.Process
	at      time.Time
}

const (
	// endedCleanTTL keeps cleanly-exited processes visible briefly in the live dock before clearing them.
	endedCleanTTL = 45 * time.Second
	// endedFailTTL keeps failed processes visible longer in the live dock before clearing them.
	endedFailTTL = 5 * time.Minute
)

func endedTTL(p *terminalv1.Process) time.Duration {
	if status(p) == failed {
		return endedFailTTL
	}
	return endedCleanTTL
}

// with returns running processes plus recently ended processes within their dock TTL, pruning older ended processes.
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

// processes is the background process listing for a window's sessions at one moment. listedAt reads each process once into the fields its
// row shows, and drawn keeps the rows from the last draw
type processes struct {
	list  []row
	at    time.Time
	drawn dockShot
}

// dockShot has the dock's last drawn head and rows and their inputs: the width, the look, whether the dock is folded, and the whole
// seconds passed since the processes were listed, which are the only input for the shown times.
type dockShot struct {
	ok          bool
	width       int
	look        theme.ID
	folded      bool
	passed      time.Duration
	head, items []string
}

// row is one process in the dock: its command, its status, its last output, its running time and the moment it ended.
type row struct {
	process *terminalv1.Process
	command string
	status  standing
	last    string
	elapsed time.Duration
	ended   time.Time
}

// The processes as listed, read off the UI loop into what their rows show, in the order the dock shows them: running ones first, the
// longest running first, then those that ended, the latest to end first. Their running times are as listed, which the dock counts on from
// there, and each ended process keeps the moment it ended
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

// rows returns every process in the session's listing, running or ended, and adds the time passed since the listing to the running times.
// A process that ended stays in the dock, so no session detail leaves the dock because time passed (I2).
func (p *processes) rows(passed time.Duration) []row {
	rows := slices.Clone(p.list)
	for i := range rows {
		if rows[i].status == running {
			rows[i].elapsed += passed
		}
	}
	return rows
}

// Live reports whether any process is running or an ended process still awaits TTL pruning.
func (p *processes) Live(time.Time) bool {
	return len(p.list) > 0
}

// activity returns a process's activity, or how it ended: "running for 3m 05s, last said: ready on :3000", "ended at 14:03 with exit code
// 0". The running time keeps every part it reached (render.Clock), so it never shortens as it grows.
func (r row) activity() string {
	if r.status == running {
		said := "running for " + render.Clock(r.elapsed)
		if r.last != "" {
			said += ", last said: " + r.last
		}
		return said
	}
	return strs.Lower(endedAt(r.process, r.ended))
}

// Rows returns the dock's head, which counts the running and ended processes and gives the first process's activity, and every process's
// rows. A folded dock is only its head. A window asks on every frame, so the rows are drawn again only once the width, the look or the fold
// changed, or a second went by that the times count.
func (p *processes) Rows(width int, now time.Time, t theme.Theme, folded bool) (head, items []string) {
	passed := max(now.Sub(p.at), 0).Truncate(time.Second)
	if s := &p.drawn; s.ok && s.width == width && s.look == t.ID() && s.folded == folded && s.passed == passed {
		return s.head, s.items
	}
	head, items = p.draw(p.rows(passed), width, t, folded)
	p.drawn = dockShot{ok: true, width: width, look: t.ID(), folded: folded, passed: passed, head: head, items: items}
	return head, items
}

// draw returns the head and each process one nest step in, or the folded line alone. Every text shows whole: the head and each process wrap
// at the dock's width under a hanging indent.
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
	// The head has its fold mark in the mark column and its words at space.Lead, as every row above a session's prompt does, and each
	// process sits one nest step in under it: its glyph where the head's words start. A dock too narrow for a column of words past a mark
	// column leaves the mark columns out, first on the head row and then on each process row, so the words never run past the width
	cols, marked := width-space.Lead, true
	if cols < 1 {
		cols, marked = max(width, 1), false
	}
	countText := strings.Join(counts, ", ")
	summary := "Background processes: " + countText
	tail := ""
	if folded {
		// The folded dock is one line, and the first command joins the counts only when the full line still fits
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

// sep separates the parts of a dock row.
const sep = " · "

// hang lays the text out wrapped at cols columns: the mark and the blanks that bring the text to space.Lead before its first row, as many
// blanks before every other row, each row painted on its own. No mark leaves the text at the first column. A width that can't hold the
// lead and a column of text leaves the lead out.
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

// line lays out one process in rows cols wide: its glyph in the mark column, then its whole command and activity at space.Lead, wrapped
// under it. Rows too narrow for a column of words past the mark column leave the glyph out.
func line(r row, cols int, t theme.Theme) []string {
	glyph, tone := glyph(r.status, t)
	ink := func(text string, c color.Color) string { return lipgloss.NewStyle().Foreground(c).Render(text) }
	return hang(ink(glyph, tone), ink(strs.Line(r.command), t.Text)+ink(sep+r.activity(), t.TextDim), cols, func(part string) string { return part })
}

// glyph returns the theme's glyph and color for a process's status.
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
