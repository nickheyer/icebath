package app

import (
	"context"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the System report.
const Screen = "system"

// systemContext is the keymap context for the report rows.
const systemContext = "system"

// debugScreen is the screen ID for sharing debug reports when asking for help.
const debugScreen = "debug"

var systemKeys = []keys.Action{
	{ID: "system.all", Context: systemContext, Label: "all", Doc: "Show all sections, or summary only", Default: []string{"a"}},
	{ID: "system.deep", Context: systemContext, Label: "deep", Doc: "Include live service checks, or read local state only",
		Default: []string{"d"}},
	{ID: "system.copy", Context: systemContext, Label: "copy", Doc: "Copy the report as text", Default: []string{"c"}},
	{ID: "system.summary", Context: systemContext, Label: "summary", Doc: "Show the setup summary to paste when asking for help",
		Default: []string{"s"}},
	{ID: "system.debug", Context: systemContext, Label: "report", Doc: "Generate a debug report to share when asking for help",
		Default: []string{"r"}},
	{ID: "system.summarycopy", Context: dumpContext, Label: "copy", Doc: "Copy the setup summary", Default: []string{"c"}},
	{ID: "system.keys", Context: dumpContext, Label: "keys", Doc: "Show partial keys in the setup summary, or only whether each is set",
		Default: []string{"k"}},
}

type screens struct{}

// Register adds the System screen to the terminal app.
func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := statusv1connect.NewStatusServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   65,
		Title:   "System",
		Short:   "View installation, provider, chat app and server status",
		Slash:   []string{"system"},
		Usage:   "[all|deep] [section] | dump [keys] [@profile]",
		Actions: systemKeys,
		Where:   map[string]string{systemContext: "the system report", dumpContext: "the setup summary"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(words)
		},
	}}
}

// page manages the System status screen state and report fetching.
type page struct {
	kit     *tui.Kit
	service statusv1connect.StatusServiceClient
	// Target profile (empty uses the active profile)
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Returns a context canceled when the screen closes
	while func() context.Context
	// Latest report request, cancel func, and sequence counter to discard stale responses
	request *statusv1.ReportRequest
	stop    context.CancelFunc
	asks    int
	report  *statusv1.ReportResponse
	reading bool
	err     error
	// Flattened display rows, source generation counter, and cached table cells
	rows  []row
	gen   int
	table table
}

// row represents a flattened report row with its parent section and nesting depth.
type row struct {
	section *statusv1.Section
	row     *statusv1.Row
	depth   int
}

// table caches rendered row cells for a given source generation and theme.
type table struct {
	gen  int
	look theme.ID
	ok   bool
	rows [][]string
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "System",
		Glyph:   t.Glyphs.Metrics,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{systemContext},
		Primary: "system.all",
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows:    p.cells,
		Group: func(i int) string {
			if i < 0 || i >= len(p.rows) || p.request.GetDepth() == statusv1.Depth_DEPTH_UNSPECIFIED {
				return ""
			}
			return p.rows[i].section.GetTitle()
		},
		Words: func(i int) string {
			if i < 0 || i >= len(p.rows) {
				return ""
			}
			r := p.rows[i]
			return strings.Join(append([]string{r.section.GetTitle(), r.row.GetLabel(), r.row.GetValue()}, r.row.GetNotes()...), " ")
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			r := p.rows[i]
			return []render.Fact{{Label: r.row.GetLabel(), Value: r.row.GetValue()}, {Label: "Section", Value: r.section.GetTitle()}}
		},
		Intro:  p.intro,
		Status: p.status,
		Empty: func() string {
			if p.reading {
				// Spinner in the footer shows progress while loading
				return ""
			}
			return tui.Waiting(true, p.err, "No status lines yet.")
		},
		Free: map[string]bool{"hub.refresh": true, "system.all": true, "system.deep": true, "system.copy": true, "system.summary": true,
			"system.debug": true},
		Hints: func(*cards.List, int) []wm.Hint {
			all, deep := "all", "deep"
			switch p.request.GetDepth() {
			case statusv1.Depth_DEPTH_FULL:
				all = "summary"
			case statusv1.Depth_DEPTH_DEEP:
				all, deep = "summary", "local only"
			}
			return []wm.Hint{{Action: "system.all", Label: all}, {Action: "system.deep", Label: deep}, {Action: "system.copy", Label: "copy"},
				{Action: "system.summary", Label: "summary"}, {Action: "system.debug", Label: "report"},
				{Action: "hub.refresh", Label: "refresh"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"system.all": func(*cards.List, int) tea.Cmd {
				request := p.again()
				request.Depth = statusv1.Depth_DEPTH_FULL
				if p.request.GetDepth() != statusv1.Depth_DEPTH_UNSPECIFIED {
					request.Depth, request.Section = statusv1.Depth_DEPTH_UNSPECIFIED, ""
				}
				return p.read(request)
			},
			"system.deep": func(*cards.List, int) tea.Cmd {
				request := p.again()
				request.Depth = statusv1.Depth_DEPTH_DEEP
				if p.request.GetDepth() == statusv1.Depth_DEPTH_DEEP {
					request.Depth = statusv1.Depth_DEPTH_FULL
				}
				return p.read(request)
			},
			"system.copy": func(*cards.List, int) tea.Cmd {
				if p.report == nil {
					return nil
				}
				return tea.Batch(clip.Copy(text(p.report)), p.hub.Done("Copied the report."))
			},
			"system.summary": func(*cards.List, int) tea.Cmd { return p.summary(false) },
			"system.debug": func(*cards.List, int) tea.Cmd {
				if p.profile != "" {
					return p.kit.Open(debugScreen, "@"+p.profile)
				}
				return p.kit.Open(debugScreen, "")
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.read(p.again()) },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	// Cancel active requests when leaving the screen
	p.while = p.kit.While(hub)
	request, summary, keys := asked(p.profile, words)
	if summary {
		return tea.Batch(cmd, p.read(request), p.summary(keys))
	}
	return tea.Batch(cmd, p.read(request))
}

// asked parses /system arguments into a report request and summary flags.
func asked(profile, words string) (*statusv1.ReportRequest, bool, bool) {
	request := &statusv1.ReportRequest{Profile: profile}
	summary, keys := false, false
	var named []string
	for _, word := range strings.Fields(words) {
		switch lower := strings.ToLower(strings.TrimLeft(word, "-")); lower {
		case "all", "full":
			request.Depth = max(request.Depth, statusv1.Depth_DEPTH_FULL)
		case "deep":
			request.Depth = statusv1.Depth_DEPTH_DEEP
		case "dump", "summary":
			summary = true
		case "keys":
			summary, keys = true, true
		default:
			named = append(named, lower)
		}
	}
	if request.Section = strings.Join(named, " "); request.Section != "" {
		request.Depth = max(request.Depth, statusv1.Depth_DEPTH_FULL)
	}
	return request, summary, keys
}

// again returns a new request for the last requested report.
func (p *page) again() *statusv1.ReportRequest {
	return &statusv1.ReportRequest{Profile: p.profile, Depth: p.request.GetDepth(), Section: p.request.GetSection()}
}

// read cancels any in-flight request and fetches the requested report while preserving previous rows until updated.
func (p *page) read(request *statusv1.ReportRequest) tea.Cmd {
	if p.stop != nil {
		p.stop()
	}
	ctx, stop := context.WithCancel(p.while())
	p.stop = stop
	p.asks++
	at := p.asks
	p.request, p.reading = request, true
	busy := "Checking system status..."
	if request.GetDepth() == statusv1.Depth_DEPTH_DEEP {
		busy = "Probing live services..."
	}
	p.hub.Busy(busy)
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		report, err := p.service.Report(ctx, request)
		if err == nil && request.GetSection() != "" && len(report.GetSections()) == 0 {
			// Fall back to matching by section display title if no section name matched
			if name := p.sectionNamed(ctx, request); name != "" {
				request.Section = name
				report, err = p.service.Report(ctx, request)
			}
		}
		return func() tea.Cmd {
			if at != p.asks {
				return nil
			}
			p.reading = false
			p.hub.Quiet()
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				p.err = err
				p.remake()
				return p.hub.Fail(lang.Reason(err))
			}
			p.report, p.err = report, nil
			p.remake()
			if left := report.GetLeft(); left != "" {
				return p.hub.Fail(left)
			}
			return nil
		}
	})
}

// sectionNamed resolves a section display title to its internal section name.
func (p *page) sectionNamed(ctx context.Context, request *statusv1.ReportRequest) string {
	every, err := p.service.Report(ctx, &statusv1.ReportRequest{Profile: request.GetProfile(), Depth: statusv1.Depth_DEPTH_FULL})
	if err != nil {
		return ""
	}
	for _, section := range every.GetSections() {
		if strings.EqualFold(section.GetTitle(), request.GetSection()) {
			return section.GetName()
		}
	}
	return ""
}

// remake flattens report sections into rows while preserving cursor position.
func (p *page) remake() {
	var rows []row
	var add func(section *statusv1.Section, in []*statusv1.Row, depth int)
	add = func(section *statusv1.Section, in []*statusv1.Row, depth int) {
		for _, r := range in {
			rows = append(rows, row{section: section, row: r, depth: depth})
			add(section, r.GetRows(), depth+1)
		}
	}
	for _, section := range p.report.GetSections() {
		add(section, section.GetRows(), 0)
	}
	p.rows = rows
	p.gen++
	p.list.Refresh()
}

// cells returns cached row cells, rebuilding them when the source generation or theme changes.
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	if p.table.ok && p.table.gen == p.gen && p.table.look == t.ID() {
		return p.table.rows
	}
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		value := r.row.GetValue()
		if r.row.GetMark() == statusv1.Mark_MARK_OFF {
			value = render.Dim(value, t)
		}
		cells[i] = []string{mark(r.row.GetMark(), t), render.Nested(r.depth, r.row.GetLabel()), value}
	}
	p.table = table{gen: p.gen, look: t.ID(), ok: true, rows: cells}
	return cells
}

// detail returns the notes for the selected row.
func (p *page) detail(r row) []string {
	return r.row.GetNotes()
}

// intro returns the line above the rows: how deep the report goes.
func (p *page) intro() []string {
	if section := p.request.GetSection(); section != "" {
		return []string{"Section: " + section + "."}
	}
	switch p.request.GetDepth() {
	case statusv1.Depth_DEPTH_FULL:
		return []string{"All sections (local state)."}
	case statusv1.Depth_DEPTH_DEEP:
		return []string{"All sections (including live service checks)."}
	}
	return []string{"System overview."}
}

// status returns the frame trailer with the report read time.
func (p *page) status() string {
	if p.report == nil {
		return ""
	}
	return "Read at " + p.report.GetRead().AsTime().Local().Format(time.TimeOnly)
}

// signs maps status marks to Unicode glyphs for plain-text exports.
var signs = sync.OnceValue(func() map[statusv1.Mark]string {
	return map[statusv1.Mark]string{statusv1.Mark_MARK_GOOD: "✓", statusv1.Mark_MARK_OFF: "○", statusv1.Mark_MARK_WARN: "⚠",
		statusv1.Mark_MARK_BAD: "✗"}
})

// mark renders a row's mark with the appropriate theme glyph and color.
func mark(m statusv1.Mark, t theme.Theme) string {
	switch m {
	case statusv1.Mark_MARK_GOOD:
		return render.Good(t.Glyphs.Success, t)
	case statusv1.Mark_MARK_OFF:
		return render.Dim(t.Glyphs.Hollow, t)
	case statusv1.Mark_MARK_WARN:
		return render.Warm(t.Glyphs.Warn, t)
	case statusv1.Mark_MARK_BAD:
		return render.Bad(t.Glyphs.Fail, t)
	}
	return ""
}

// text renders the report as plain text with section headers, glyphs, notes, and indentation.
func text(report *statusv1.ReportResponse) string {
	var out strings.Builder
	var write func(rows []*statusv1.Row, depth int)
	write = func(rows []*statusv1.Row, depth int) {
		indent := strings.Repeat("  ", depth+1)
		marks := signs()
		for _, r := range rows {
			line := indent + r.GetLabel()
			if sign := marks[r.GetMark()]; sign != "" {
				line = indent + sign + " " + r.GetLabel()
			}
			if r.GetValue() != "" {
				line += ": " + r.GetValue()
			}
			out.WriteString(line + "\n")
			for _, note := range r.GetNotes() {
				out.WriteString(indent + "  " + note + "\n")
			}
			write(r.GetRows(), depth+1)
		}
	}
	for i, section := range report.GetSections() {
		if i > 0 {
			out.WriteString("\n")
		}
		out.WriteString(section.GetTitle() + "\n")
		write(section.GetRows(), 0)
	}
	if left := report.GetLeft(); left != "" {
		out.WriteString("\n" + left + "\n")
	}
	return out.String()
}
