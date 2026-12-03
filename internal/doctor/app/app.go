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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the doctor
const Screen = "doctor"

// Keymap context of the rows of the doctor
const doctorContext = "doctor"

var doctorKeys = []keys.Action{
	{ID: "doctor.repair", Context: doctorContext, Label: "repair", Doc: "Repair the finding in hand, then check it again", Default: []string{"f"}},
	{ID: "doctor.repairall", Context: doctorContext, Label: "repair all", Doc: "Repair every finding that can be repaired, then check again",
		Default: []string{"F"}},
	{ID: "doctor.dismiss", Context: doctorContext, Label: "dismiss", Doc: "Accept the finding in hand as it is, or count it again",
		Default: []string{"d"}},
	{ID: "doctor.live", Context: doctorContext, Label: "live", Doc: "Run the live checks too, which make real calls, or leave them out",
		Default: []string{"l"}},
	{ID: "doctor.fine", Context: doctorContext, Label: "fine", Doc: "Show the findings that are fine too, or only the others",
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
		Short:   "Check this install of icebath and repair what is wrong",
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

// The doctor of one profile: the checks of the last run asked for, each check's findings as it finished, what the run came to, and the rows
// made of them
type page struct {
	kit     *tui.Kit
	service doctorv1connect.DoctorServiceClient
	// Profile checked, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Context of what the page reads, which ends once it leaves the screen
	while func() context.Context
	// The run going on or last made, and how to stop it
	request *doctorv1.RunRequest
	stop    context.CancelFunc
	// Count of the runs started, so what a run replaced still says is dropped
	runs int
	// What the last run planned, found and came to
	areas   []*doctorv1.Area
	plan    []*doctorv1.Check
	results map[string]*doctorv1.Result
	summary *doctorv1.Summary
	running bool
	err     error
	// The findings that are fine show too
	fine bool
	// The rows as last made, and the count of the times what they are made of changed
	rows  []row
	gen   int
	table table
}

// A row of the page: a check still running, a repair made, or a finding
type row struct {
	check   *doctorv1.Check
	repair  *doctorv1.Repair
	finding *doctorv1.Finding
	// The check ran and found nothing to say
	quiet bool
}

// Rows as last made and the count of changes and look they were made for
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
		Columns: []render.Column{{}, {Max: 28}, {Flex: 1}},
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
			case p.running:
				return ""
			case p.err != nil:
				return tui.Reason(p.err)
			case len(p.plan) == 0:
				return "No check of the doctor matches."
			}
			return "Everything checked is fine. " + p.kit.Env.Keys.Display("doctor.fine") + " shows each check."
		},
		Free: map[string]bool{"hub.refresh": true, "doctor.repairall": true, "doctor.live": true, "doctor.fine": true},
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
							label = "count again"
						}
						hints = append(hints, wm.Hint{Action: "doctor.dismiss", Label: label})
					}
				}
			}
			if p.summary.GetRepairable() > 0 {
				hints = append(hints, wm.Hint{Action: "doctor.repairall", Label: "repair all"})
			}
			live := "live"
			if p.request.GetLive() {
				live = "not live"
			}
			return append(hints, wm.Hint{Action: "doctor.live", Label: live}, wm.Hint{Action: "hub.refresh", Label: "again"})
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
				return p.start(request, "Repairing what can be repaired...")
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
	// A run ends with the page leaving the screen, and every check still going with it
	p.while = p.kit.While(hub)
	return tea.Batch(cmd, p.start(asked(p.profile, words), "Checking..."))
}

// The run the words after /doctor ask for: fix, live and offline as they say, every other word an area, a check or the start of one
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

// The last run asked for again, checking what it checked without its repairs
func (p *page) again() *doctorv1.RunRequest {
	return &doctorv1.RunRequest{Profile: p.profile, Only: slices.Clone(p.request.GetOnly()), Live: p.request.GetLive(),
		Offline: p.request.GetOffline()}
}

// Title of the area, its id for one the service did not list
func (p *page) areaTitle(id string) string {
	for _, area := range p.areas {
		if area.GetId() == id {
			return area.GetTitle()
		}
	}
	return id
}

// Whether the finding says something is wrong
func wrong(f *doctorv1.Finding) bool {
	return f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL
}

// Starts the run, the one going on stopped: the plan shows the checks as they wait, and each check's findings take the place of its row as
// it finishes. What a run that was replaced still says is dropped
func (p *page) start(request *doctorv1.RunRequest, busy string) tea.Cmd {
	if p.stop != nil {
		p.stop()
	}
	ctx, stop := context.WithCancel(p.while())
	p.stop = stop
	p.runs++
	at := p.runs
	p.request, p.plan, p.results, p.summary, p.err, p.running = request, nil, map[string]*doctorv1.Result{}, nil, nil, true
	p.remake()
	p.hub.Busy(busy)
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
			p.hub.Quiet()
			if err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
				p.err = err
				p.remake()
				return p.hub.Fail(tui.Reason(err))
			}
			p.remake()
			return p.said()
		}
	})
}

// Takes in one thing the run said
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

// What the hub says once a run ended: what was repaired, what is wrong, or that all is fine
func (p *page) said() tea.Cmd {
	s := p.summary
	switch {
	case s == nil:
		return nil
	case s.GetUnrepaired() > 0:
		return p.hub.Fail(fmt.Sprintf("%s failed. The rows say why.", strs.Count(int(s.GetUnrepaired()), "repair")))
	case s.GetRepaired() > 0:
		return p.hub.Done(fmt.Sprintf("Made %s.", strs.Count(int(s.GetRepaired()), "repair")))
	case p.request.GetFinding() != "":
		return p.hub.Done("That finding needs no repair now.")
	case s.GetFailures()+s.GetWarnings() == 0:
		return p.hub.Done("Everything checked is fine.")
	}
	return nil
}

// Makes the rows anew from what the run said, the cursor kept where it was
func (p *page) remake() {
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
			if finding.GetStatus() == doctorv1.Status_STATUS_GOOD && !p.fine {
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
	p.list.Refresh()
}

// Cells of the rows, made again only once what they show changed
func (p *page) cells() [][]string {
	if p.table.ok && p.table.gen == p.gen && p.table.fine == p.fine {
		return p.table.rows
	}
	t := p.kit.Env.Theme
	cells := make([][]string, len(p.rows))
	for i, r := range p.rows {
		title := r.check.GetTitle()
		switch {
		case r.repair != nil && r.repair.GetError() != "":
			cells[i] = []string{render.Bad("✗", t), title, render.Bad("The repair failed", t)}
		case r.repair != nil:
			cells[i] = []string{render.Good("✓", t), title, render.Good("Repaired: ", t) + r.repair.GetSaid()}
		case r.quiet:
			cells[i] = []string{render.Good("✓", t), title, render.Dim("Nothing to say", t)}
		case r.finding == nil:
			cells[i] = []string{render.Dim("...", t), title, render.Dim("Checking...", t)}
		default:
			text := r.finding.GetText()
			if r.finding.GetDismissed() {
				text = render.Dim(text+" (dismissed)", t)
			}
			cells[i] = []string{p.mark(r.finding), title, text}
		}
	}
	p.table = table{gen: p.gen, fine: p.fine, rows: cells, ok: true}
	return cells
}

// Mark of a finding in its color
func (p *page) mark(f *doctorv1.Finding) string {
	t := p.kit.Env.Theme
	if f.GetDismissed() {
		return render.Dim("·", t)
	}
	switch f.GetStatus() {
	case doctorv1.Status_STATUS_GOOD:
		return render.Good("✓", t)
	case doctorv1.Status_STATUS_WARN:
		return render.Warm("⚠", t)
	case doctorv1.Status_STATUS_FAIL:
		return render.Bad("✗", t)
	}
	return render.Cool("·", t)
}

// Lines under the rows about the row in hand
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Dim(r.check.GetName(), t)}
	switch {
	case r.repair != nil && r.repair.GetError() != "":
		return append(lines, strs.Full(r.repair.GetError()))
	case r.repair != nil:
		return append(lines, r.repair.GetSaid())
	case r.quiet:
		return append(lines, "The check found nothing to say.")
	case r.finding == nil:
		return append(lines, "The check is running.")
	}
	f := r.finding
	lines = append(lines, strs.Full(f.GetText()))
	if f.GetDetail() != "" {
		lines = append(lines, render.Dim(f.GetDetail(), t))
	}
	if f.GetFix() != "" && f.GetStatus() != doctorv1.Status_STATUS_GOOD {
		lines = append(lines, "", f.GetFix())
	}
	if f.GetRepairable() && !f.GetDismissed() {
		lines = append(lines, "", p.kit.Env.Keys.Display("doctor.repair")+" repairs it.")
	}
	if f.GetDismissed() {
		lines = append(lines, "", "Dismissed: the doctor no longer counts it. "+p.kit.Env.Keys.Display("doctor.dismiss")+" counts it again.")
	}
	return append(lines, render.Dim(f.GetRef(), t))
}

// Lines above the rows: what the page is and what the run looks at
func (p *page) intro() []string {
	var what []string
	if len(p.request.GetOnly()) > 0 {
		what = append(what, "Checking "+strings.Join(p.request.GetOnly(), ", ")+".")
	}
	switch {
	case p.request.GetLive():
		what = append(what, "Live checks make real calls.")
	case p.request.GetOffline():
		what = append(what, "Nothing reaches the network.")
	default:
		what = append(what, "Live checks are left out: "+p.kit.Env.Keys.Display("doctor.live")+" runs them.")
	}
	return []string{"icebath checks this install, finding by finding, and says what to do. " + strings.Join(what, " ")}
}

// Trailer of the frame: how far the run got, then what it came to
func (p *page) status() string {
	s := p.summary
	if s == nil {
		if !p.running {
			return ""
		}
		return fmt.Sprintf("%d of %d checked", len(p.results), len(p.plan))
	}
	parts := []string{strs.Count(int(s.GetChecks()), "check")}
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

// Repairs one finding, its check run again after
func (p *page) repairOne(f *doctorv1.Finding) tea.Cmd {
	request := p.again()
	request.Finding = f.GetRef()
	request.Only = nil
	return p.start(request, "Repairing...")
}

// Dismisses the finding, or counts it again, then reads the checks again so the counts follow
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
