package app

import (
	"context"
	"strings"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the report of this install
const Screen = "system"

// Keymap context of the rows of the report
const systemContext = "system"

// Screen of the debug report, which shares the report of the install to ask for help
const debugScreen = "debug"

var systemKeys = []keys.Action{
	{ID: "system.all", Context: systemContext, Label: "all", Doc: "Show every section, or the one screen again", Default: []string{"a"}},
	{ID: "system.deep", Context: systemContext, Label: "deep", Doc: "Ask services how they answer too, or read this computer alone",
		Default: []string{"d"}},
	{ID: "system.copy", Context: systemContext, Label: "copy", Doc: "Copy the report as it shows, as text", Default: []string{"c"}},
	{ID: "system.summary", Context: systemContext, Label: "summary", Doc: "Show the setup summary to paste when you ask for help",
		Default: []string{"s"}},
	{ID: "system.debug", Context: systemContext, Label: "debug report", Doc: "Make a debug report to share when you ask for help",
		Default: []string{"r"}},
	{ID: "system.summarycopy", Context: dumpContext, Label: "copy", Doc: "Copy the setup summary", Default: []string{"c"}},
	{ID: "system.keys", Context: dumpContext, Label: "keys", Doc: "Show the ends of keys in the setup summary, or only whether each is set",
		Default: []string{"k"}},
}

type screens struct{}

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
		Short:   "See how this install stands: icebath, models, chat apps, the server and the rest",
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

// The report of one profile: the last one asked for, the rows made of it, and the reading going on
type page struct {
	kit     *tui.Kit
	service statusv1connect.StatusServiceClient
	// Profile reported, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Context of what the page reads, which ends once it leaves the screen
	while func() context.Context
	// The report asked for last, how to stop the reading of it, and the count of readings asked, so a reading a later one replaced is
	// dropped
	request *statusv1.ReportRequest
	stop    context.CancelFunc
	asks    int
	report  *statusv1.ReportResponse
	reading bool
	err     error
	// The rows as last made, and the count of the times what they are made of changed
	rows  []row
	gen   int
	table table
}

// A row of the page: one thing the report says, under its section, and how deep under another row it sits
type row struct {
	section *statusv1.Section
	row     *statusv1.Row
	depth   int
}

// Cells as last made, and the count of changes they were made for
type table struct {
	gen  int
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
		Columns: []render.Column{{}, {Max: 30}, {Flex: 1}},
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
		Intro:  p.intro,
		Status: p.status,
		Banner: func() string {
			if p.err != nil {
				return render.Bad(tui.Reason(p.err), p.kit.Env.Theme)
			}
			return ""
		},
		Empty: func() string {
			switch {
			case p.reading:
				return ""
			case p.err != nil:
				return tui.Reason(p.err)
			case p.request.GetSection() != "":
				return "No part of icebath says anything under " + p.request.GetSection() + "."
			}
			return "No part of icebath said anything."
		},
		Free: map[string]bool{"hub.refresh": true, "system.all": true, "system.deep": true, "system.copy": true, "system.summary": true,
			"system.debug": true},
		Hints: func(*cards.List, int) []wm.Hint {
			all, deep := "all", "deep"
			switch p.request.GetDepth() {
			case statusv1.Depth_DEPTH_FULL:
				all = "one screen"
			case statusv1.Depth_DEPTH_DEEP:
				all, deep = "one screen", "not deep"
			}
			return []wm.Hint{{Action: "system.all", Label: all}, {Action: "system.deep", Label: deep}, {Action: "system.copy", Label: "copy"},
				{Action: "system.summary", Label: "summary"}, {Action: "system.debug", Label: "debug report"},
				{Action: "hub.refresh", Label: "again"}}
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
				return tea.Batch(clip.Copy(text(p.report)), p.hub.Done("Copied the report as it shows."))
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
	// A reading ends with the page leaving the screen
	p.while = p.kit.While(hub)
	request, summary, keys := asked(p.profile, words)
	if summary {
		return tea.Batch(cmd, p.read(request), p.summary(keys))
	}
	return tea.Batch(cmd, p.read(request))
}

// The report the words after /system ask for: all for every section, deep for the checks that reach out too, every other word the name
// or title of one section; and whether they ask for the setup summary, with dump or summary, and for the ends of its keys, with keys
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

// The report asked for last, asked again
func (p *page) again() *statusv1.ReportRequest {
	return &statusv1.ReportRequest{Profile: p.profile, Depth: p.request.GetDepth(), Section: p.request.GetSection()}
}

// Reads the report asked for, the reading going on stopped; the rows of the last report stay until this one is read
func (p *page) read(request *statusv1.ReportRequest) tea.Cmd {
	if p.stop != nil {
		p.stop()
	}
	ctx, stop := context.WithCancel(p.while())
	p.stop = stop
	p.asks++
	at := p.asks
	p.request, p.reading = request, true
	busy := "Reading how this install stands..."
	if request.GetDepth() == statusv1.Depth_DEPTH_DEEP {
		busy = "Asking services how they answer..."
	}
	p.hub.Busy(busy)
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		report, err := p.service.Report(ctx, request)
		if err == nil && request.GetSection() != "" && len(report.GetSections()) == 0 {
			// A section asked for by its title is read again under its name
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
				return p.hub.Fail(tui.Reason(err))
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

// Name of the section whose title the request names, in any case, read off the UI loop from every section of the report; empty for none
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

// Makes the rows anew from the report, each row followed by the rows under it, the cursor kept where it was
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

// Cells of the rows, made again only once what they show changed
func (p *page) cells() [][]string {
	if p.table.ok && p.table.gen == p.gen {
		return p.table.rows
	}
	t := p.kit.Env.Theme
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		value := r.row.GetValue()
		if r.row.GetMark() == statusv1.Mark_MARK_OFF {
			value = render.Dim(value, t)
		}
		cells[i] = []string{mark(r.row.GetMark(), t), strings.Repeat("  ", r.depth) + r.row.GetLabel(), value}
	}
	p.table = table{gen: p.gen, ok: true, rows: cells}
	return cells
}

// Lines under the rows about the row in hand: what it says whole and the sentences under it
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Dim(r.section.GetTitle(), t), r.row.GetLabel() + ": " + r.row.GetValue()}
	lines = append(lines, r.row.GetNotes()...)
	if len(r.row.GetRows()) > 0 {
		lines = append(lines, render.Dim("The rows under it say more.", t))
	}
	return lines
}

// Lines above the rows: what the page is and how deep the report goes
func (p *page) intro() []string {
	bound := p.kit.Env.Keys
	var said string
	switch p.request.GetDepth() {
	case statusv1.Depth_DEPTH_FULL:
		said = "Every section, read from this computer. " + bound.Display("system.deep") + " asks services how they answer too."
	case statusv1.Depth_DEPTH_DEEP:
		said = "Every section, and services asked how they answer."
	default:
		said = "A line or two of each part. " + bound.Display("system.all") + " shows every section."
	}
	if section := p.request.GetSection(); section != "" {
		said = "The section " + section + " alone."
	}
	return []string{"How this install of icebath stands. " + said}
}

// Trailer of the frame: when the report was read
func (p *page) status() string {
	if p.report == nil {
		return ""
	}
	return "Read at " + p.report.GetRead().AsTime().Local().Format(time.TimeOnly)
}

// Sign of each mark a row has, none for a plain fact, as the report writes them in text
var signs = map[statusv1.Mark]string{statusv1.Mark_MARK_GOOD: "✓", statusv1.Mark_MARK_OFF: "○", statusv1.Mark_MARK_WARN: "⚠",
	statusv1.Mark_MARK_BAD: "✗"}

// Sign of a row's mark in its color, empty for a plain fact
func mark(m statusv1.Mark, t theme.Theme) string {
	switch m {
	case statusv1.Mark_MARK_GOOD:
		return render.Good(signs[m], t)
	case statusv1.Mark_MARK_OFF:
		return render.Dim(signs[m], t)
	case statusv1.Mark_MARK_WARN:
		return render.Warm(signs[m], t)
	case statusv1.Mark_MARK_BAD:
		return render.Bad(signs[m], t)
	}
	return ""
}

// The report as plain text, as a copy of it reads: the title of each section over its rows, each row with its sign and the sentences
// under it, the rows under a row further in, then what was left out
func text(report *statusv1.ReportResponse) string {
	var out strings.Builder
	var write func(rows []*statusv1.Row, depth int)
	write = func(rows []*statusv1.Row, depth int) {
		indent := strings.Repeat("  ", depth+1)
		for _, r := range rows {
			line := indent + r.GetLabel()
			if sign := signs[r.GetMark()]; sign != "" {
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
