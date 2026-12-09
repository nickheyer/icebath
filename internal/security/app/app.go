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

// Screen identifies the security audit screen
const Screen = "security"

// context is the keymap context for the actions on this screen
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
		Short: "Find and fix security issues",
		Slash: []string{"security"},
		Usage: "[@profile] [run]",
		Where: map[string]string{context: "security page"},
		Actions: []keys.Action{
			{ID: "security.fix", Context: context, Label: "fix", Doc: "Fix the selected issue", Default: []string{"f"}},
			{ID: "security.all", Context: context, Label: "fix all", Doc: "Fix all supported issues",
				Default: []string{"F"}},
			{ID: "security.dismiss", Context: context, Label: "dismiss", Doc: "Dismiss or restore the selected finding",
				Default: []string{"x"}},
			{ID: "security.passed", Context: context, Label: "show passed", Doc: "Show or hide checks that found nothing unsafe",
				Default: []string{"tab"}},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			s := &screen{kit: kit, service: service, profile: name}
			return s.open(strings.EqualFold(strings.TrimSpace(rest), "run"))
		},
	}}
}

// row is one page row: a finding, or a check that found nothing, failed to run or was skipped
type row struct {
	finding *securityv1.Finding
	check   *securityv1.Check
}

type screen struct {
	kit     *tui.Kit
	service securityv1connect.SecurityServiceClient
	// profile selects the profile for the page. Empty selects the profile in use
	profile string
	hub     *cards.Hub
	list    *cards.List
	// The report as last read, and its rows in the order the page lists them
	report  *securityv1.Report
	rows    []row
	showAll bool
	loaded  bool
	err     error
	// gen counts the reports shown. cells has the row cells from the last build, made is the gen value for that build, and look is the
	// theme that the build used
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
		Columns: []render.Column{{}, {Flex: 1}},
		// When the report was made and what it found sit in the frame's trailer, so no row moves when a report arrives
		Status: s.status,
		Rows:   s.table,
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
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return facts(s.rows[i])
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "No audit yet.") },
		Free:  map[string]bool{"hub.refresh": true, "security.all": true, "security.passed": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var out []wm.Hint
			if i >= 0 && i < len(s.rows) && s.rows[i].finding != nil {
				finding := s.rows[i].finding
				if finding.GetRepairs() != "" && !finding.GetDismissed() {
					out = append(out, wm.Hint{Action: "security.fix", Label: "fix"})
				}
				label := "dismiss"
				if finding.GetDismissed() {
					label = "restore"
				}
				out = append(out, wm.Hint{Action: "security.dismiss", Label: label})
			}
			if s.repairable() > 0 {
				out = append(out, wm.Hint{Action: "security.all", Label: "fix all"})
			}
			passed := "show passed"
			if s.showAll {
				passed = "issues only"
			}
			return append(out, wm.Hint{Action: "security.passed", Label: passed}, wm.Hint{Action: "hub.refresh", Label: "audit"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":      func(l *cards.List, i int) tea.Cmd { return s.fix(l, i) },
			"security.fix": func(l *cards.List, i int) tea.Cmd { return s.fix(l, i) },
			"security.all": func(l *cards.List, _ int) tea.Cmd {
				n := s.repairable()
				if n == 0 {
					return s.hub.Say("These issues need manual fixes.", cards.NoteInfo)
				}
				l.Confirm(cards.Question{Text: fmt.Sprintf("Fix %s?", strs.Count(n, "finding")), Verb: "Fix"},
					func() tea.Cmd { return s.repair(nil) })
				return nil
			},
			"security.dismiss": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(s.rows) || s.rows[i].finding == nil {
					return nil
				}
				return s.dismiss(s.rows[i].finding)
			},
			"security.passed": func(*cards.List, int) tea.Cmd {
				s.showAll = !s.showAll
				s.show(s.report)
				return nil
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

// status returns the frame's trailer: when the report was made and how many open findings it has at each severity.
func (s *screen) status() string {
	if s.report == nil {
		return ""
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
	at := "Audited " + strs.Relative(s.report.GetAt().AsTime())
	if len(tally) == 0 {
		var failed, passed int
		for _, check := range s.report.GetChecks() {
			switch {
			case check.GetFailure() != "":
				failed++
			case check.GetSkipped() == "" && check.GetFindings() == 0:
				passed++
			}
		}
		if failed > 0 {
			return at + " · Nothing unsafe found · " + strs.Count(failed, "check") + " could not run"
		}
		if passed > 0 {
			return at + " · Nothing unsafe found · " + strs.Count(passed, "check") + " passed"
		}
		return at + " · Nothing unsafe found"
	}
	return at + " · " + strings.Join(tally, ", ")
}

// table returns the row cells. It builds them again only after another report is shown or the look changes, and otherwise returns the
// cached cells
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
			cells[i] = []string{r.check.GetTitle(), render.Warm(strs.Line(r.check.GetFailure()), t)}
		case r.check.GetSkipped() != "":
			cells[i] = []string{render.Dim(r.check.GetTitle(), t), render.Dim(r.check.GetSkipped(), t)}
		default:
			cells[i] = []string{r.check.GetTitle(), render.Good(cmp.Or(strings.TrimSuffix(r.check.GetLooked(), "."), "Nothing unsafe found"), t)}
		}
	}
	s.cells, s.made, s.look = cells, s.gen, t.ID()
	return cells
}

// tinted colors a finding title by its severity
func tinted(severity, title string, t theme.Theme) string {
	switch severity {
	case security.Critical.String(), security.High.String():
		return render.Bad(title, t)
	case security.Medium.String():
		return render.Warm(title, t)
	}
	return title
}

// group returns the row heading: the severity for an open finding, Dismissed for a dismissed finding, and the check outcome for a check row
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

// detail returns the lines under the list about a row: why the finding is unsafe, what to do, and whether it is dismissed. A check row
// says what it looked at, or why it could not check.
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
		return lines
	}
	f := r.finding
	var about, fix, dismissed []string
	if text := f.GetAbout(); text != "" {
		about = []string{text}
	}
	if text := f.GetFix(); text != "" {
		fix = []string{text}
	}
	if f.GetDismissed() {
		dismissed = []string{render.Dim("Dismissed. It doesn't count.", t)}
	}
	return render.Blocks(about, fix, dismissed)
}

// facts returns a row's labeled values: a finding's severity, check, repair and id, or a check's name.
func facts(r row) []render.Fact {
	if r.finding == nil {
		return []render.Fact{{Label: "Check", Value: r.check.GetName()}}
	}
	f := r.finding
	severity, _ := security.ParseSeverity(f.GetSeverity())
	repairs := ""
	if !f.GetDismissed() {
		repairs = f.GetRepairs()
	}
	return []render.Fact{{Label: "Severity", Value: severity.Title()}, {Label: "Check", Value: f.GetCheckTitle()},
		{Label: "Fix does", Value: repairs}, {Label: "ID", Value: f.GetId()}}
}

// repairable counts the open findings that icebath can fix automatically
func (s *screen) repairable() int {
	n := 0
	for _, finding := range s.report.GetFindings() {
		if finding.GetRepairs() != "" && !finding.GetDismissed() {
			n++
		}
	}
	return n
}

// show shows the report: the findings in report order, then checks that could not run, plus skipped and passing checks when showAll is on
func (s *screen) show(report *securityv1.Report) {
	if report == nil {
		return
	}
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
	if s.showAll {
		s.rows = slices.Concat(rows, failed, skipped, passed)
	} else {
		s.rows = slices.Concat(rows, failed)
	}
	s.gen++
	s.list.Refresh()
}

// audit audits the profile again and shows the new report
func (s *screen) audit() tea.Cmd {
	s.hub.Busy("Checking packages for known vulnerabilities...")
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
		failed := 0
		for _, check := range done.GetReport().GetChecks() {
			if check.GetFailure() != "" {
				failed++
			}
		}
		if standing == 0 {
			if failed > 0 {
				s.hub.Quiet()
				return s.kit.WM.Toast("Audited: nothing unsafe found, but "+strs.Count(failed, "check")+" could not run.", wm.Warn, wm.DefaultToastTTL)
			}
			return s.hub.Done("Audited, and nothing unsafe was found.")
		}
		return s.hub.Done("Audited, and " + strs.Agreeing(standing, "finding", "is open", "are open") + ".")
	})
}

// fix asks before icebath fixes the finding in row i, and the question explains what the repair does
func (s *screen) fix(l *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(s.rows) || s.rows[i].finding == nil {
		return nil
	}
	finding := s.rows[i].finding
	if finding.GetRepairs() == "" {
		return s.hub.Say("This issue needs a manual fix. "+finding.GetFix(), cards.NoteInfo)
	}
	l.Confirm(cards.Question{Text: finding.GetRepairs() + " Go ahead?", Verb: "Fix"},
		func() tea.Cmd { return s.repair([]string{finding.GetId()}) })
	return nil
}

// repair asks icebath to fix the findings with the given IDs, or every fixable finding when ids is empty, then shows the updated audit
func (s *screen) repair(ids []string) tea.Cmd {
	s.hub.Busy("Fixing...")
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
			return s.hub.Done("No fixes needed.")
		}
		return s.hub.Done(strings.Join(said, " "))
	})
}

// dismiss dismisses the finding, or restores it to the totals when it was dismissed
func (s *screen) dismiss(finding *securityv1.Finding) tea.Cmd {
	restore := finding.GetDismissed()
	return tui.Call(s.hub, func() (*securityv1.DismissResponse, error) {
		return s.service.Dismiss(s.kit.Env.Ctx, &securityv1.DismissRequest{Profile: s.profile, Ids: []string{finding.GetId()}, Restore: restore})
	}, func(done *securityv1.DismissResponse) tea.Cmd {
		s.show(done.GetReport())
		if restore {
			return s.hub.Done("Finding restored.")
		}
		return s.hub.Done("Dismissed the finding, which no longer counts in the totals.")
	})
}
