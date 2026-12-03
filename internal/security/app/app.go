package app

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/security"
	securityv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the security audit
const Screen = "security"

// Keymap context of the screen's own actions
const context = "security"

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := securityv1connect.NewSecurityServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupSafety,
		Order: 25,
		Title: "Security",
		Short: "See what makes icebath unsafe here, and put it right",
		Slash: []string{"security"},
		Usage: "[@profile] [run]",
		Where: map[string]string{context: "security page"},
		Actions: []keys.Action{
			{ID: "security.fix", Context: context, Label: "put right", Doc: "Have icebath put the finding in hand right", Default: []string{"f"}},
			{ID: "security.all", Context: context, Label: "put all right", Doc: "Have icebath put right every finding it can",
				Default: []string{"F"}},
			{ID: "security.dismiss", Context: context, Label: "dismiss", Doc: "Dismiss the finding in hand, or count it again",
				Default: []string{"x"}},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			s := &screen{kit: kit, service: service, profile: name}
			return s.open(strings.EqualFold(strings.TrimSpace(rest), "run"))
		},
	}}
}

// One row of the page: a finding, or a check that found nothing, could not look or was left out
type row struct {
	finding *securityv1.Finding
	check   *securityv1.Check
}

type screen struct {
	kit     *tui.Kit
	service securityv1connect.SecurityServiceClient
	// Profile the page was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// The report as last read, and its rows in the order the page lists them
	report *securityv1.Report
	rows   []row
	loaded bool
	err    error
	// Count of the reports shown, and the cells of the rows as last made from one, with the look they were made in
	gen   int
	made  int
	look  theme.ID
	cells [][]string
}

func (s *screen) open(audit bool) tea.Cmd {
	t := s.kit.Env.Theme
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Security",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen,
		Context: context,
		Shared:  []string{cards.HubContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}},
		Intro:   s.intro,
		Rows:    s.table,
		Group: func(i int) string {
			if i < 0 || i >= len(s.rows) {
				return ""
			}
			return group(s.rows[i])
		},
		Words: func(i int) string {
			if i < 0 || i >= len(s.rows) || s.rows[i].finding == nil {
				return ""
			}
			return s.rows[i].finding.GetId() + " " + s.rows[i].finding.GetAbout()
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return s.detail(s.rows[i])
		},
		Empty: func() string {
			return tui.Waiting(s.loaded, s.err, "Nothing was audited yet. "+s.kit.Env.Keys.Display("hub.refresh")+" audits now.")
		},
		Free: map[string]bool{"hub.refresh": true, "security.all": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var out []wm.Hint
			if i >= 0 && i < len(s.rows) && s.rows[i].finding != nil {
				finding := s.rows[i].finding
				if finding.GetRepairs() != "" && !finding.GetDismissed() {
					out = append(out, wm.Hint{Action: "security.fix", Label: "put right"})
				}
				label := "dismiss"
				if finding.GetDismissed() {
					label = "count again"
				}
				out = append(out, wm.Hint{Action: "security.dismiss", Label: label})
			}
			if s.repairable() > 0 {
				out = append(out, wm.Hint{Action: "security.all", Label: "put all right"})
			}
			return append(out, wm.Hint{Action: "hub.refresh", Label: "audit again"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":      func(l *cards.List, i int) tea.Cmd { return s.fix(l, i) },
			"security.fix": func(l *cards.List, i int) tea.Cmd { return s.fix(l, i) },
			"security.all": func(l *cards.List, _ int) tea.Cmd {
				n := s.repairable()
				if n == 0 {
					return s.hub.Done("Nothing that stands is something icebath can put right itself.")
				}
				l.Confirm(cards.Question{Text: fmt.Sprintf("Have icebath put right %s?", strs.Count(n, "finding")), Verb: "Put right"},
					func() tea.Cmd { return s.repair(nil) })
				return nil
			},
			"security.dismiss": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(s.rows) || s.rows[i].finding == nil {
					return nil
				}
				return s.dismiss(s.rows[i].finding)
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.audit() },
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(Screen, s.list)
	s.hub = hub
	if audit {
		return tea.Batch(cmd, s.audit())
	}
	s.hub.Busy("Reading the last audit...")
	return tea.Batch(cmd, tui.Call(s.hub, func() (*securityv1.ReportResponse, error) {
		return s.service.Report(s.kit.Env.Ctx, &securityv1.ReportRequest{Profile: s.profile})
	}, func(read *securityv1.ReportResponse) tea.Cmd {
		if read.GetReport() == nil {
			return s.audit()
		}
		s.hub.Quiet()
		s.show(read.GetReport())
		return nil
	}))
}

// Lines above the rows: when the report was made and how many findings stand at each severity
func (s *screen) intro() []string {
	t := s.kit.Env.Theme
	if s.report == nil {
		return []string{render.Dim("What makes icebath unsafe here, as each feature is set up, and the known flaws of what it runs.", t)}
	}
	counts := map[string]int{}
	for _, finding := range s.report.GetFindings() {
		if !finding.GetDismissed() {
			counts[finding.GetSeverity()]++
		}
	}
	var tally []string
	for severity := security.Critical; severity >= security.Unknown; severity-- {
		if n := counts[severity.String()]; n > 0 {
			tally = append(tally, fmt.Sprintf("%d %s", n, severity))
		}
	}
	at := "Audited " + render.Relative(s.report.GetAt().AsTime())
	if len(tally) == 0 {
		return []string{render.Good(at+". Nothing unsafe found.", t)}
	}
	line := at + ": " + strings.Join(tally, ", ") + "."
	if counts[security.Critical.String()]+counts[security.High.String()] > 0 {
		return []string{render.Bad(line, t)}
	}
	return []string{render.Warm(line, t)}
}

// Cells of the rows, made again only once another report is shown or the look changed, the very rows handed back otherwise
func (s *screen) table() [][]string {
	if s.cells != nil && s.made == s.gen && s.look == s.kit.Env.Theme.ID() {
		return s.cells
	}
	t := s.kit.Env.Theme
	cells := make([][]string, len(s.rows))
	for i, r := range s.rows {
		switch {
		case r.finding != nil && r.finding.GetDismissed():
			cells[i] = []string{render.Dim(r.finding.GetTitle(), t), render.Dim(r.finding.GetCheckTitle(), t)}
		case r.finding != nil:
			cells[i] = []string{tinted(r.finding.GetSeverity(), r.finding.GetTitle(), t), render.Dim(r.finding.GetCheckTitle(), t)}
		case r.check.GetFailure() != "":
			cells[i] = []string{r.check.GetTitle(), render.Warm(strs.Clip(strs.Line(r.check.GetFailure()), 80), t)}
		case r.check.GetSkipped() != "":
			cells[i] = []string{render.Dim(r.check.GetTitle(), t), render.Dim(r.check.GetSkipped(), t)}
		default:
			cells[i] = []string{r.check.GetTitle(), render.Good(cmp.Or(strings.TrimSuffix(r.check.GetLooked(), "."), "Nothing unsafe found"), t)}
		}
	}
	s.cells, s.made, s.look = cells, s.gen, t.ID()
	return cells
}

// Title of a finding in the color of how serious it is
func tinted(severity, title string, t theme.Theme) string {
	switch severity {
	case security.Critical.String(), security.High.String():
		return render.Bad(title, t)
	case security.Medium.String():
		return render.Warm(title, t)
	}
	return title
}

// Heading of the row: the severity of a finding that stands, else what became of it or of its check
func group(r row) string {
	switch {
	case r.finding != nil && r.finding.GetDismissed():
		return "Dismissed"
	case r.finding != nil:
		severity, _ := security.ParseSeverity(r.finding.GetSeverity())
		return severity.Title()
	case r.check.GetFailure() != "":
		return "Could not check"
	case r.check.GetSkipped() != "":
		return "Left out"
	}
	return "Nothing found"
}

// Lines under the list about a row: why the finding is unsafe, what to do and what a repair does; what a check looked at, or why it could
// not
func (s *screen) detail(r row) []string {
	t := s.kit.Env.Theme
	if r.finding == nil {
		var lines []string
		if looked := r.check.GetLooked(); looked != "" {
			lines = append(lines, looked)
		}
		if failure := r.check.GetFailure(); failure != "" {
			lines = append(lines, render.Warm(failure, t))
		}
		if skipped := r.check.GetSkipped(); skipped != "" {
			lines = append(lines, render.Dim(skipped, t))
		}
		return append(lines, render.Dim(r.check.GetName(), t))
	}
	f := r.finding
	severity, _ := security.ParseSeverity(f.GetSeverity())
	lines := []string{tinted(f.GetSeverity(), severity.Title()+", found by the check of "+strs.Lower(f.GetCheckTitle()), t)}
	if about := f.GetAbout(); about != "" {
		lines = append(lines, "", about)
	}
	if fix := f.GetFix(); fix != "" {
		lines = append(lines, "", "What to do: "+fix)
	}
	if repairs := f.GetRepairs(); repairs != "" && !f.GetDismissed() {
		lines = append(lines, "", s.kit.Env.Keys.Display("security.fix")+" puts it right: "+repairs)
	}
	if f.GetDismissed() {
		lines = append(lines, "", render.Dim("Dismissed: it counts for nothing until "+s.kit.Env.Keys.Display("security.dismiss")+
			" counts it again.", t))
	}
	return append(lines, "", render.Dim(f.GetId(), t))
}

// How many findings that stand icebath can put right itself
func (s *screen) repairable() int {
	n := 0
	for _, finding := range s.report.GetFindings() {
		if finding.GetRepairs() != "" && !finding.GetDismissed() {
			n++
		}
	}
	return n
}

// Shows the report: the findings as it orders them, then the checks that could not look, those left out and those that found nothing
func (s *screen) show(report *securityv1.Report) {
	s.report, s.loaded, s.err = report, true, nil
	var rows, failed, skipped, passed []row
	for _, finding := range report.GetFindings() {
		rows = append(rows, row{finding: finding})
	}
	for _, check := range report.GetChecks() {
		switch {
		case check.GetFailure() != "":
			failed = append(failed, row{check: check})
		case check.GetSkipped() != "":
			skipped = append(skipped, row{check: check})
		case check.GetFindings() == 0:
			passed = append(passed, row{check: check})
		}
	}
	s.rows = slices.Concat(rows, failed, skipped, passed)
	s.gen++
	s.list.Refresh()
}

// Audits the profile again and shows what it found
func (s *screen) audit() tea.Cmd {
	s.hub.Busy("Auditing... asking OSV about every package takes a moment")
	return tui.Call(s.hub, func() (*securityv1.AuditResponse, error) {
		return s.service.Audit(s.kit.Env.Ctx, &securityv1.AuditRequest{Profile: s.profile})
	}, func(done *securityv1.AuditResponse) tea.Cmd {
		s.show(done.GetReport())
		standing := 0
		for _, finding := range done.GetReport().GetFindings() {
			if !finding.GetDismissed() {
				standing++
			}
		}
		if standing == 0 {
			return s.hub.Done("Audited. Nothing unsafe found.")
		}
		return s.hub.Done("Audited. " + strs.Agreeing(standing, "finding", "stands", "stand") + ".")
	})
}

// Asks before icebath puts the finding of the row right, saying what the repair does
func (s *screen) fix(l *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(s.rows) || s.rows[i].finding == nil {
		return nil
	}
	finding := s.rows[i].finding
	if finding.GetRepairs() == "" {
		return s.hub.Done("Only you can put this right. " + finding.GetFix())
	}
	l.Confirm(cards.Question{Text: finding.GetRepairs() + " Go ahead?", Verb: "Put right"},
		func() tea.Cmd { return s.repair([]string{finding.GetId()}) })
	return nil
}

// Has icebath put right the findings of the ids, every one it can for none, then shows the audit after
func (s *screen) repair(ids []string) tea.Cmd {
	s.hub.Busy("Putting it right...")
	return tui.Call(s.hub, func() (*securityv1.RepairResponse, error) {
		return s.service.Repair(s.kit.Env.Ctx, &securityv1.RepairRequest{Profile: s.profile, Ids: ids})
	}, func(done *securityv1.RepairResponse) tea.Cmd {
		s.show(done.GetReport())
		var said, failed []string
		for _, one := range done.GetRepaired() {
			if one.GetFailure() != "" {
				failed = append(failed, strs.Full(one.GetTitle())+" "+one.GetFailure())
				continue
			}
			said = append(said, one.GetSaid())
		}
		if len(failed) > 0 {
			return s.hub.Fail(strings.Join(append(said, failed...), " "))
		}
		if len(said) == 0 {
			return s.hub.Done("Nothing needed putting right.")
		}
		return s.hub.Done(strings.Join(said, " "))
	})
}

// Dismisses the finding, or counts it again when it was dismissed
func (s *screen) dismiss(finding *securityv1.Finding) tea.Cmd {
	restore := finding.GetDismissed()
	return tui.Call(s.hub, func() (*securityv1.DismissResponse, error) {
		return s.service.Dismiss(s.kit.Env.Ctx, &securityv1.DismissRequest{Profile: s.profile, Ids: []string{finding.GetId()}, Restore: restore})
	}, func(done *securityv1.DismissResponse) tea.Cmd {
		s.show(done.GetReport())
		if restore {
			return s.hub.Done("Counting it again.")
		}
		return s.hub.Done("Dismissed. It stays listed, and counts for nothing.")
	})
}
