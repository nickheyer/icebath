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
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the screen ID for the doctor
const Screen = "doctor"

// doctorContext is the keymap context for the doctor rows
const doctorContext = "doctor"

var doctorKeys = []keys.Action{
	{ID: "doctor.repair", Context: doctorContext, Label: "repair", Doc: "Repair the selected issue and recheck", Default: []string{"f"}},
	{ID: "doctor.repairall", Context: doctorContext, Label: "repair all", Doc: "Repair every finding that can be repaired, then check again",
		Default: []string{"F"}},
	{ID: "doctor.dismiss", Context: doctorContext, Label: "dismiss", Doc: "Dismiss or restore the selected finding",
		Default: []string{"d"}},
	{ID: "doctor.live", Context: doctorContext, Label: "live", Doc: "Run the live checks too, which make real calls, or leave them out",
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
		Where:   map[string]string{doctorContext: "the doctor"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, words := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(words)
		},
	}}
}

// page is the doctor page for one profile: the checks that the last run requested, the findings for each finished check, the run summary,
// and the rows built from them
type page struct {
	kit     *tui.Kit
	service doctorv1connect.DoctorServiceClient
	// profile is the checked profile, or the profile in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// while returns the context for page reads, which ends once the page leaves the screen
	while func() context.Context
	// request is the active or last run request, and stop cancels the active run
	request *doctorv1.RunRequest
	stop    context.CancelFunc
	// runs counts the started runs, so the page drops events from a replaced run
	runs int
	// areas and plan come from the last run plan, results has each finished check result, and summary is the run summary
	areas   []*doctorv1.Area
	plan    []*doctorv1.Check
	results map[string]*doctorv1.Result
	summary *doctorv1.Summary
	running bool
	err     error
	// fine shows passing and informational findings too
	fine bool
	// rows are the last built rows, gen counts changes to the run data, and table caches the row cells
	rows  []row
	gen   int
	table table
	// Selection remembered across a re-run so the cursor returns to the same finding instead of jumping to row 0.
	keepRef   string
	keepCheck string
	keepAt    int
}

// row is one page row: a running check, a finished repair, or a finding
type row struct {
	check   *doctorv1.Check
	repair  *doctorv1.Repair
	finding *doctorv1.Finding
	// The check ran and found nothing to say
	quiet bool
}

// table caches the row cells together with the change count and the fine setting that produced them
type table struct {
	gen  int
	fine bool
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
	// A run ends when the page leaves the screen, and every running check ends with it
	p.while = p.kit.While(hub)
	return tea.Batch(cmd, p.start(asked(p.profile, words), "Checking..."))
}

// asked builds the run request from the words after /doctor. The words fix, live and offline turn on those options, and every other word
// selects an area, a check or the start of a check name. With fix, a word with a slash selects a single finding to repair
func asked(profile, words string) *doctorv1.RunRequest {
	request := &doctorv1.RunRequest{Profile: profile}
	for _, word := range strings.Fields(words) {
		switch lower := strings.ToLower(strings.TrimLeft(word, "-")); {
		case lower == "fix" || lower == "repair":
			request.Repair = true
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

// again returns the last run request without its repairs
func (p *page) again() *doctorv1.RunRequest {
	return &doctorv1.RunRequest{Profile: p.profile, Only: slices.Clone(p.request.GetOnly()), Live: p.request.GetLive(),
		Offline: p.request.GetOffline()}
}

// areaTitle returns the area title, or the area ID when the service did not list the area
func (p *page) areaTitle(id string) string {
	for _, area := range p.areas {
		if area.GetId() == id {
			return area.GetTitle()
		}
	}
	return id
}

// wrong reports whether the finding is a warning or a failure
func wrong(f *doctorv1.Finding) bool {
	return f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL
}

// start stops the active run and starts the requested run. The plan shows each waiting check, and the check findings replace its row when
// the check finishes. Events from a replaced run are dropped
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

// take applies one event from the run stream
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

// said returns the toast after a run that repaired something: how many repairs failed or were made, or that the requested finding does
// not need a repair now. A check-only run has no toast, because its rows and the frame's trailer show the results.
func (p *page) said() tea.Cmd {
	s := p.summary
	switch {
	case s == nil:
		return nil
	case s.GetUnrepaired() > 0:
		return p.hub.Fail(strs.Count(int(s.GetUnrepaired()), "repair") + " failed.")
	case s.GetRepaired() > 0:
		return p.hub.Done(fmt.Sprintf("Made %s.", strs.Count(int(s.GetRepaired()), "repair")))
	case p.request.GetFinding() != "":
		return p.hub.Done("That finding does not need a repair now.")
	}
	return nil
}

// remake rebuilds the rows from the run events and keeps the cursor on the same row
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

// findKeep returns the row matching the selection remembered before a re-run started, preferring the exact finding ref.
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

// cells returns the row cells and rebuilds them only after the rows or the fine setting change
func (p *page) cells() [][]string {
	if p.table.ok && p.table.gen == p.gen && p.table.fine == p.fine {
		return p.table.rows
	}
	t := p.kit.Env.Theme
	counts := make(map[string]int, len(p.rows))
	for _, r := range p.rows {
		counts[r.check.GetName()]++
	}
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		title := r.check.GetTitle()
		switch {
		case r.repair != nil && r.repair.GetError() != "":
			cells[i] = []string{render.Bad(t.Glyphs.Fail, t), title, render.Bad("The repair failed", t)}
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
	p.table = table{gen: p.gen, fine: p.fine, rows: cells, ok: true}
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

// truncateRunes cuts s to at most maxRunes runes and ends a cut text with three periods. A limit too small for the periods cuts the text
// without them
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

// mark returns a finding's mark in its color, from the theme's glyphs.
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

// detail returns the lines under the rows about the selected row: what the check found and its detail, the fix, and whether the finding
// is dismissed. The row's facts give the check and its reference.
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.repair != nil && r.repair.GetError() != "":
		return []string{strs.Full(r.repair.GetError())}
	case r.repair != nil:
		return []string{r.repair.GetSaid()}
	case r.quiet:
		return []string{"The check did not return any details."}
	case r.finding == nil:
		return []string{"The check is running."}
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
		dismissed = []string{render.Dim("Dismissed. The doctor no longer counts it.", t)}
	}
	return render.Blocks(found, fix, dismissed)
}

// status returns the frame's trailer: the run's chosen checks and whether it makes live calls or stays offline, then how far the run got,
// then its outcome. The trailer sits in the frame, so it changes without moving any row.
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
			parts = append(parts, fmt.Sprintf("%d of %d checked", len(p.results), len(p.plan)))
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

// repairOne repairs one finding and then runs its check again
func (p *page) repairOne(f *doctorv1.Finding) tea.Cmd {
	request := p.again()
	request.Finding = f.GetRef()
	request.Only = nil
	return p.start(request, "Repairing...")
}

// dismiss dismisses the finding or counts it again, then runs the checks again so the counts update
func (p *page) dismiss(f *doctorv1.Finding) tea.Cmd {
	restore := f.GetDismissed()
	verb := "Dismissing..."
	if restore {
		verb = "Counting it again..."
	}
	p.hub.Busy(verb)
	return tui.Call(p.hub, func() (*doctorv1.DismissResponse, error) {
		return p.service.Dismiss(p.kit.Env.Ctx, &doctorv1.DismissRequest{Profile: p.profile, Ref: f.GetRef(), Restore: restore})
	}, func(*doctorv1.DismissResponse) tea.Cmd {
		note := "The doctor no longer counts it."
		if restore {
			note = "The doctor counts it again."
		}
		return tea.Batch(p.hub.Done(note), p.start(p.again(), "Checking..."))
	})
}
