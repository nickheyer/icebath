package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the Doctor screen ID.
const Screen = "doctor"

// doctorContext is the keymap context for doctor rows.
const doctorContext = "doctor"

var doctorKeys = []keys.Action{
	{ID: "doctor.repair", Context: doctorContext, Label: "repair", Doc: "Repair the selected issue and recheck", Default: []string{"f"}},
	{ID: "doctor.repairall", Context: doctorContext, Label: "repair all", Doc: "Repair all repairable findings and recheck",
		Default: []string{"F"}},
	{ID: "doctor.dismiss", Context: doctorContext, Label: "dismiss", Doc: "Dismiss or restore the selected finding",
		Default: []string{"d"}},
	{ID: "doctor.live", Context: doctorContext, Label: "live", Doc: "Toggle live checks that make real external calls",
		Default: []string{"l"}},
	{ID: "doctor.fine", Context: doctorContext, Label: "show all", Doc: "Show or hide informational and passing findings",
		Default: []string{"tab"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := doctorv1connect.NewDoctorServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   70,
		Title:   "Doctor",
		Short:   "Check this installation and fix problems",
		Slash:   []string{"doctor"},
		Usage:   "[fix] [live] [offline] [area or check...] [@profile]",
		Actions: doctorKeys,
		Where:   map[string]string{doctorContext: "Doctor"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(words)
		},
	}}
}

// page renders the Doctor screen for one profile, tracking the check plan, results, summary, and display rows.
type page struct {
	kit     *tui.Kit
	service doctorv1connect.DoctorServiceClient
	// Target profile name, or active profile when empty.
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Returns a context canceled when the screen closes.
	while func() context.Context
	// Active or most recent run request and its cancellation function.
	request *doctorv1.RunRequest
	stop    context.CancelFunc
	// Monotonic run counter used to discard stale stream events.
	runs int
	// Run plan, completed results keyed by check name, and final summary.
	areas   []*doctorv1.Area
	plan    []*doctorv1.Check
	results map[string]*doctorv1.Result
	summary *doctorv1.Summary
	running bool
	err     error
	// Show passing and informational findings.
	fine bool
	// Cached display rows and generation counter.
	rows  []row
	gen   int
	table table
	// Selection state preserved across re-runs so the cursor stays on the same finding.
	keepRef   string
	keepCheck string
	keepAt    int
}

// row represents one list item: a pending check, a repair result, or a finding.
type row struct {
	check   *doctorv1.Check
	repair  *doctorv1.Repair
	finding *doctorv1.Finding
	// Check completed with no findings to display.
	quiet bool
}

// table caches rendered row cells keyed by row generation, fine flag, and theme ID.
type table struct {
	gen  int
	fine bool
	look theme.ID
	rows [][]string
	ok   bool
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Doctor",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{doctorContext},
		Primary: "doctor.repair",
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows:    p.cells,
		Group: func(i int) string {
			if i < 0 || i >= len(p.rows) {
				return ""
			}
			return p.areaTitle(p.rows[i].check.GetArea())
		},
		Words: func(i int) string {
			if i < 0 || i >= len(p.rows) {
				return ""
			}
			r := p.rows[i]
			return strings.Join([]string{r.check.GetName(), r.finding.GetDetail(), r.finding.GetFix(), r.finding.GetRef()}, " ")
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
			return []render.Fact{{Label: "Check", Value: r.check.GetName()}, {Label: "Reference", Value: r.finding.GetRef()}}
		},
		Status: p.status,
		Empty:  func() string { return tui.Waiting(!p.running, p.err, "No problems found.") },
		Free:   map[string]bool{"hub.refresh": true, "doctor.repairall": true, "doctor.live": true, "doctor.fine": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			hints := []wm.Hint{}
			if i >= 0 && i < len(p.rows) {
				if f := p.rows[i].finding; f != nil {
					if f.GetRepairable() && !f.GetDismissed() {
						hints = append(hints, wm.Hint{Action: "doctor.repair", Label: "repair"})
					}
					if wrong(f) {
						label := "dismiss"
						if f.GetDismissed() {
							label = "restore"
						}
						hints = append(hints, wm.Hint{Action: "doctor.dismiss", Label: label})
					}
				}
			}
			if p.summary.GetRepairable() > 0 {
				hints = append(hints, wm.Hint{Action: "doctor.repairall", Label: "repair all"})
			}
			live, passed := "live", "show all"
			if p.request.GetLive() {
				live = "skip live"
			}
			if p.fine {
				passed = "issues only"
			}
			return append(hints, wm.Hint{Action: "doctor.live", Label: live}, wm.Hint{Action: "doctor.fine", Label: passed},
				wm.Hint{Action: "hub.refresh", Label: "refresh"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"doctor.repair": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) || !p.rows[i].finding.GetRepairable() || p.rows[i].finding.GetDismissed() {
					return nil
				}
				return p.repairOne(p.rows[i].finding)
			},
			"doctor.repairall": func(*cards.List, int) tea.Cmd {
				request := p.again()
				request.Repair = true
				return p.start(request, "Repairing supported issues...")
			},
			"doctor.dismiss": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) || !wrong(p.rows[i].finding) {
					return nil
				}
				return p.dismiss(p.rows[i].finding)
			},
			"doctor.live": func(*cards.List, int) tea.Cmd {
				request := p.again()
				request.Live = !p.request.GetLive()
				return p.start(request, "Checking...")
			},
			"doctor.fine": func(*cards.List, int) tea.Cmd {
				p.fine = !p.fine
				p.remake()
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.start(p.again(), "Checking...") },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	// Cancel active checks when the screen closes.
	p.while = p.kit.While(hub)
	return tea.Batch(cmd, p.start(asked(p.profile, words), "Checking..."))
}

// asked parses /doctor arguments into a RunRequest, accepting fix/repair in any word position.
func asked(profile, words string) *doctorv1.RunRequest {
	request := &doctorv1.RunRequest{Profile: profile}
	tokens := strings.Fields(words)
	for _, word := range tokens {
		if lower := strings.ToLower(strings.TrimLeft(word, "-")); lower == "fix" || lower == "repair" {
			request.Repair = true
		}
	}
	for _, word := range tokens {
		switch lower := strings.ToLower(strings.TrimLeft(word, "-")); {
		case lower == "fix" || lower == "repair":
		case lower == "live":
			request.Live = true
		case lower == "offline":
			request.Offline = true
		case strings.Contains(word, "/") && request.Repair:
			request.Finding = word
		case strings.Contains(word, "/"):
			name, _, _ := strings.Cut(word, "/")
			request.Only = append(request.Only, name)
		default:
			request.Only = append(request.Only, word)
		}
	}
	if request.Finding != "" {
		request.Only = nil
	}
	return request
}

// again clones the last RunRequest with Repair cleared.
func (p *page) again() *doctorv1.RunRequest {
	return &doctorv1.RunRequest{Profile: p.profile, Only: slices.Clone(p.request.GetOnly()), Live: p.request.GetLive(),
		Offline: p.request.GetOffline()}
}

// areaTitle returns the display title for area id, falling back to id.
func (p *page) areaTitle(id string) string {
	for _, area := range p.areas {
		if area.GetId() == id {
			return area.GetTitle()
		}
	}
	return id
}

// wrong reports whether f is a warning or failure.
func wrong(f *doctorv1.Finding) bool {
	return f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL
}

// start cancels any active run, starts a new run stream, and discards events from superseded runs.
func (p *page) start(request *doctorv1.RunRequest, busy string) tea.Cmd {
	if p.stop != nil {
		p.stop()
	}
	ctx, stop := context.WithCancel(p.while())
	p.stop = stop
	p.runs++
	at := p.runs
	p.keepRef, p.keepCheck, p.keepAt = "", "", -1
	if request.GetFinding() == "" && p.list != nil {
		if i := p.list.Index(); i >= 0 && i < len(p.rows) {
			r := p.rows[i]
			p.keepRef, p.keepCheck = r.finding.GetRef(), r.check.GetName()
		}
	}
	p.request, p.plan, p.results, p.summary, p.err, p.running = request, nil, map[string]*doctorv1.Result{}, nil, nil, true
	p.remake()
	note := p.hub.Busy(busy)
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		stream, err := p.service.Run(ctx, request)
		if err == nil {
			defer stream.Close()
			for {
				var event *doctorv1.RunResponse
				if event, err = stream.Receive(); err != nil {
					break
				}
				p.kit.ApplyTo(p.hub, func() tea.Cmd {
					if at == p.runs {
						p.take(event)
					}
					return nil
				})
			}
		}
		return func() tea.Cmd {
			if at != p.runs {
				return nil
			}
			p.running = false
			p.hub.Over(note)
			if err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
				p.err = err
				p.remake()
				return p.hub.Fail(lang.Reason(err))
			}
			p.remake()
			return p.said()
		}
	})
}

// take applies one streamed run event.
func (p *page) take(event *doctorv1.RunResponse) {
	switch kind := event.GetKind().(type) {
	case *doctorv1.RunResponse_Plan:
		p.areas, p.plan = kind.Plan.GetAreas(), kind.Plan.GetChecks()
	case *doctorv1.RunResponse_Result:
		p.results[kind.Result.GetCheck().GetName()] = kind.Result
	case *doctorv1.RunResponse_Summary:
		p.summary = kind.Summary
	}
	p.remake()
}

// said returns a summary toast after a repair run.
func (p *page) said() tea.Cmd {
	s := p.summary
	switch {
	case s == nil:
		return nil
	case s.GetUnrepaired() > 0:
		return p.hub.Fail(strs.Count(int(s.GetUnrepaired()), "repair") + " failed.")
	case s.GetRepaired() > 0:
		return p.hub.Done(fmt.Sprintf("Applied %s.", strs.Count(int(s.GetRepaired()), "repair")))
	case p.request.GetFinding() != "":
		return p.hub.Done("That finding does not currently need repair.")
	}
	return nil
}

// remake rebuilds display rows and restores the previous row selection.
func (p *page) remake() {
	if p.list != nil && p.keepAt >= 0 && p.list.Index() != p.keepAt {
		p.keepRef, p.keepCheck, p.keepAt = "", "", -1
	}
	var rows []row
	for _, check := range p.plan {
		result, done := p.results[check.GetName()]
		if !done {
			rows = append(rows, row{check: check})
			continue
		}
		for _, repair := range result.GetRepairs() {
			rows = append(rows, row{check: check, repair: repair})
		}
		shown := false
		for _, finding := range result.GetFindings() {
			if !p.fine && (finding.GetStatus() == doctorv1.Status_STATUS_GOOD || finding.GetStatus() == doctorv1.Status_STATUS_NOTE) {
				continue
			}
			rows = append(rows, row{check: check, finding: finding})
			shown = true
		}
		if !shown && p.fine {
			rows = append(rows, row{check: check, quiet: true})
		}
	}
	p.rows = rows
	p.gen++
	if p.list != nil {
		p.list.Refresh()
		if p.keepRef != "" || p.keepCheck != "" {
			if idx := p.findKeep(); idx >= 0 {
				p.list.Select(idx)
			}
			p.keepAt = p.list.Index()
		}
	}
	if !p.running {
		p.keepRef, p.keepCheck, p.keepAt = "", "", -1
	}
}

// findKeep returns the row index matching the saved selection, preferring the exact finding reference.
func (p *page) findKeep() int {
	if p.keepRef != "" {
		for i, r := range p.rows {
			if r.finding != nil && r.finding.GetRef() == p.keepRef {
				return i
			}
		}
	}
	if p.keepCheck != "" {
		for i, r := range p.rows {
			if r.check.GetName() == p.keepCheck {
				return i
			}
		}
	}
	return -1
}

// cells returns cached rendered row cells, rebuilding when rows, fine, or theme changes.
func (p *page) cells() [][]string {
	t := p.kit.Env.Theme
	if p.table.ok && p.table.gen == p.gen && p.table.fine == p.fine && p.table.look == t.ID() {
		return p.table.rows
	}
	counts := make(map[string]int, len(p.rows))
	for _, r := range p.rows {
		counts[r.check.GetName()]++
	}
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		title := r.check.GetTitle()
		switch {
		case r.repair != nil && r.repair.GetError() != "":
			cells[i] = []string{render.Bad(t.Glyphs.Fail, t), title, render.Bad("Repair failed", t)}
		case r.repair != nil:
			cells[i] = []string{render.Good(t.Glyphs.Success, t), title, render.Good("Repaired: ", t) + r.repair.GetSaid()}
		case r.quiet:
			cells[i] = []string{render.Good(t.Glyphs.Success, t), title, ""}
		case r.finding == nil:
			cells[i] = []string{render.Dim(t.Glyphs.Hollow, t), title, render.Dim("Checking...", t)}
		default:
			text := r.finding.GetText()
			if counts[r.check.GetName()] > 1 {
				if tag := findingTag(r.finding); tag != "" {
					title += " · " + tag
					text = strings.TrimPrefix(text, tag+": ")
				}
			}
			if r.finding.GetDismissed() {
				text = render.Dim(text+" (dismissed)", t)
			}
			cells[i] = []string{p.mark(r.finding), title, text}
		}
	}
	p.table = table{gen: p.gen, fine: p.fine, look: t.ID(), rows: cells, ok: true}
	return cells
}

const maxFindingTagRunes = 24

// findingTag returns a short distinguishing label (at most maxFindingTagRunes) when one check reports multiple findings.
func findingTag(f *doctorv1.Finding) string {
	if f == nil {
		return ""
	}
	if head, _, ok := strings.Cut(f.GetText(), ": "); ok && len([]rune(head)) > 0 && len([]rune(head)) <= maxFindingTagRunes {
		return head
	}
	ref := f.GetRef()
	if _, key, ok := strings.Cut(ref, "/"); ok && key != "" {
		ref = key
	}
	if _, rest, ok := strings.Cut(ref, ":"); ok && rest != "" {
		ref = rest
	}
	ref = strings.ReplaceAll(ref, "_", " ")
	var tag string
	if strings.Contains(ref, ",") {
		var items []string
		for _, part := range strings.Split(ref, ",") {
			if s := strings.TrimSpace(part); s != "" {
				items = append(items, s)
			}
		}
		if len(items) > 1 {
			suffix := fmt.Sprintf(" +%d", len(items)-1)
			limit := maxFindingTagRunes - len([]rune(suffix))
			tag = truncateRunes(items[0], max(limit, 1)) + suffix
		} else if len(items) == 1 {
			tag = items[0]
		}
	} else {
		tag = strings.TrimSpace(ref)
	}
	return truncateRunes(tag, maxFindingTagRunes)
}

// truncateRunes truncates s to at most maxRunes runes, appending "..." if space permits.
func truncateRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:max(maxRunes, 0)])
	}
	return string(r[:maxRunes-3]) + "..."
}

// mark returns the themed status icon for f.
func (p *page) mark(f *doctorv1.Finding) string {
	t := p.kit.Env.Theme
	if f.GetDismissed() {
		return render.Dim(t.Glyphs.Mask, t)
	}
	switch f.GetStatus() {
	case doctorv1.Status_STATUS_GOOD:
		return render.Good(t.Glyphs.Success, t)
	case doctorv1.Status_STATUS_WARN:
		return render.Warm(t.Glyphs.Warn, t)
	case doctorv1.Status_STATUS_FAIL:
		return render.Bad(t.Glyphs.Fail, t)
	}
	return render.Cool(t.Glyphs.Mask, t)
}

// detail returns the detail pane lines for the selected row.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.repair != nil && r.repair.GetError() != "":
		return []string{strs.Full(r.repair.GetError())}
	case r.repair != nil:
		return []string{r.repair.GetSaid()}
	case r.quiet:
		return []string{"Check returned no details."}
	case r.finding == nil:
		return []string{"Check is running."}
	}
	f := r.finding
	found := []string{strs.Full(f.GetText())}
	if f.GetDetail() != "" {
		found = append(found, render.Dim(f.GetDetail(), t))
	}
	var fix, dismissed []string
	if f.GetFix() != "" && f.GetStatus() != doctorv1.Status_STATUS_GOOD {
		fix = []string{f.GetFix()}
	}
	if f.GetDismissed() {
		dismissed = []string{render.Dim("Dismissed (excluded from Doctor totals).", t)}
	}
	return render.Blocks(found, fix, dismissed)
}

// status returns the frame footer summary.
func (p *page) status() string {
	var parts []string
	if only := p.request.GetOnly(); len(only) > 0 {
		parts = append(parts, strings.Join(only, ", "))
	}
	switch {
	case p.request.GetLive():
		parts = append(parts, "Live")
	case p.request.GetOffline():
		parts = append(parts, "Offline")
	}
	s := p.summary
	if s == nil {
		if p.running {
			parts = append(parts, fmt.Sprintf("%d/%d checked", len(p.results), len(p.plan)))
		}
		return strings.Join(parts, " · ")
	}
	parts = append(parts, strs.Count(int(s.GetChecks()), "check"))
	if n := s.GetFailures(); n > 0 {
		parts = append(parts, strs.Count(int(n), "failure"))
	}
	if n := s.GetWarnings(); n > 0 {
		parts = append(parts, strs.Count(int(n), "warning"))
	}
	if n := s.GetRepairable(); n > 0 {
		parts = append(parts, strs.Number(float64(n))+" to repair")
	}
	if n := s.GetDismissed(); n > 0 {
		parts = append(parts, strs.Number(float64(n))+" dismissed")
	}
	return strings.Join(parts, " · ") + " · " + strs.Span((time.Duration(s.GetTook()) * time.Millisecond).Round(100*time.Millisecond))
}

// repairOne repairs a single finding and re-runs its check.
func (p *page) repairOne(f *doctorv1.Finding) tea.Cmd {
	request := p.again()
	request.Finding = f.GetRef()
	request.Only = nil
	return p.start(request, "Repairing...")
}

// dismiss toggles dismissal for a finding and refreshes the checks.
func (p *page) dismiss(f *doctorv1.Finding) tea.Cmd {
	restore := f.GetDismissed()
	verb := "Dismissing..."
	if restore {
		verb = "Restoring..."
	}
	p.hub.Busy(verb)
	return tui.Call(p.hub, func() (*doctorv1.DismissResponse, error) {
		return p.service.Dismiss(p.kit.Env.Ctx, &doctorv1.DismissRequest{Profile: p.profile, Ref: f.GetRef(), Restore: restore})
	}, func(*doctorv1.DismissResponse) tea.Cmd {
		note := "Dismissed finding."
		if restore {
			note = "Restored finding."
		}
		return tea.Batch(p.hub.Done(note), p.start(p.again(), "Checking..."))
	})
}
