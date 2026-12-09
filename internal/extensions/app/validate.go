package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// askValidate asks which folder or pack to validate, then shows what an install would do with that folder or pack
func (s *extensions) askValidate() tea.Cmd {
	f := s.kit.Flow(s.hub, "Validate an extension or a pack")
	fields := []cards.Field{{ID: "path", Label: "Folder or pack", Required: true, Path: cards.PathFile,
		Help: "An extension's folder or a pack's file you write. Its code runs as a trial, reaching nothing outside it."}}
	return f.Ask("", fields, "Validate", func(values map[string]string) tea.Cmd {
		return s.validate(f, strings.TrimSpace(values["path"]))
	})
}

// validate checks the folder or pack and shows its report. The report can run the check again, which reads the files from disk again
func (s *extensions) validate(f *tui.Flow, path string) tea.Cmd {
	s.hub.Busy("Validating " + path + "...")
	return tui.Call(s.hub, func() (*extensionsv1.ValidateResponse, error) {
		return s.service.Validate(s.kit.Env.Ctx, &extensionsv1.ValidateRequest{Profile: s.profile, Path: path})
	}, func(r *extensionsv1.ValidateResponse) tea.Cmd {
		s.hub.Quiet()
		return s.validated(f, r)
	})
}

// validated shows the validation report: the install verdict, each finding at its file and line with refusals first, what the extension
// may do and what its code registered
func (s *extensions) validated(f *tui.Flow, r *extensionsv1.ValidateResponse) tea.Cmd {
	t := s.kit.Env.Theme
	var rows []entry
	verdict := entry{label: "Install"}
	switch {
	case r.GetRefused():
		verdict.value, verdict.about = render.Bad("Refuses it", t), []string{"An install refuses it for what is marked as refused below."}
	case slices.ContainsFunc(r.GetFindings(), func(f *extensionsv1.Finding) bool {
		return f.GetLevel() == extensionsv1.FindingLevel_FINDING_LEVEL_WARNED
	}):
		verdict.value, verdict.about = render.Warm("Installable", t), []string{"It can be installed. Review the warnings below."}
	default:
		verdict.value, verdict.about = render.Good("Installable", t), []string{"It can be installed without changes."}
	}
	rows = append(rows, verdict)
	findings := slices.Clone(r.GetFindings())
	slices.SortStableFunc(findings, func(a, b *extensionsv1.Finding) int { return int(b.GetLevel()) - int(a.GetLevel()) })
	for _, finding := range findings {
		where := finding.GetFile()
		if line := finding.GetLine(); line > 0 {
			where += fmt.Sprintf(":%d", line)
		}
		text := finding.GetText()
		switch finding.GetLevel() {
		case extensionsv1.FindingLevel_FINDING_LEVEL_REFUSED:
			text = render.Bad(text, t)
		case extensionsv1.FindingLevel_FINDING_LEVEL_WARNED:
			text = render.Warm(text, t)
		default:
			text = render.Dim(text, t)
		}
		rows = append(rows, entry{label: where, value: text, about: []string{finding.GetText()}})
	}
	for _, line := range r.GetAllows() {
		rows = append(rows, entry{label: "May", value: line, about: []string{line}})
	}
	for _, registered := range r.GetRegistered() {
		rows = append(rows, entry{label: "Registers " + strs.Plural(registered.GetNoun()), value: strings.Join(registered.GetNames(), ", "),
			about: registered.GetNames()})
	}
	path := r.GetPath()
	rows = append(rows, entry{act: &step{"Validate again", "Reads it again from disk.", "again", func(*cards.List) tea.Cmd {
		return s.validate(f, path)
	}}})
	cells := make([][]string, len(rows))
	for i, e := range rows {
		cells[i] = s.entryCells(e, nil)
	}
	title := strs.Filled(r.GetTitle(), r.GetName(), path)
	view := cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Validate " + title,
		Glyph:   t.Glyphs.Ext,
		Key:     Screen + ".validate",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{path} },
		Columns: configapp.Columns,
		Rows:    func() [][]string { return cells },
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			if rows[i].act != nil {
				return []string{rows[i].act.about}
			}
			return rows[i].about
		},
		Hints: func(_ *cards.List, i int) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: "again"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(*cards.List, int) tea.Cmd { return s.validate(f, path) },
		},
	})
	expanded := view.ToggleDetail()
	return tea.Batch(expanded, f.Show(view))
}

// checkup is one extension doctor result, a finding or a repair, with the check that produced it
type checkup struct {
	check   *doctorv1.Check
	finding *doctorv1.Finding
	repair  *doctorv1.Repair
}

// doctorPage opens the extension doctor page. It runs every doctor check named extensions.*, except live checks, when the page opens and
// shows each finding with its fix. The user can repair a repairable finding in place and dismiss an accepted finding.
func (s *extensions) doctorPage() tea.Cmd {
	var rows []checkup
	var view *cards.List
	var running bool
	var failed error
	var names []string
	run := func(request *doctorv1.RunRequest, busy string) tea.Cmd {
		running, failed, rows = true, nil, nil
		view.Refresh()
		s.hub.Busy(busy)
		ctx := s.kit.Env.Ctx
		return tui.AsyncTo(s.hub, func() func() tea.Cmd {
			if len(names) == 0 {
				plan, err := s.doctor.Checks(ctx, &doctorv1.ChecksRequest{Profile: s.profile, Live: true})
				if err != nil {
					return func() tea.Cmd {
						running, failed = false, err
						view.Refresh()
						return s.hub.Fail(lang.Reason(err))
					}
				}
				for _, check := range plan.GetChecks() {
					if strings.HasPrefix(check.GetName(), "extensions.") && check.GetReach() != doctorv1.Reach_REACH_LIVE {
						names = append(names, check.GetName())
					}
				}
			}
			if request.GetFinding() == "" {
				request.Only = names
			}
			var got []checkup
			stream, err := s.doctor.Run(ctx, request)
			if err == nil {
				defer stream.Close()
				for {
					var event *doctorv1.RunResponse
					if event, err = stream.Receive(); err != nil {
						break
					}
					if result := event.GetResult(); result != nil {
						for _, repair := range result.GetRepairs() {
							got = append(got, checkup{check: result.GetCheck(), repair: repair})
						}
						for _, finding := range result.GetFindings() {
							got = append(got, checkup{check: result.GetCheck(), finding: finding})
						}
					}
				}
			}
			return func() tea.Cmd {
				running, rows = false, got
				s.hub.Quiet()
				if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
					failed = err
					view.Refresh()
					return s.hub.Fail(lang.Reason(err))
				}
				view.Refresh()
				return nil
			}
		})
	}
	again := func() tea.Cmd { return run(&doctorv1.RunRequest{Profile: s.profile}, "Checking the extensions...") }
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Extension doctor",
		Glyph:   s.kit.Env.Theme.Glyphs.Findings,
		Key:     Screen + ".doctor",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows: func() [][]string {
			t := s.kit.Env.Theme
			cells := make([][]string, len(rows))
			for i, r := range rows {
				switch {
				case r.repair != nil && r.repair.GetError() != "":
					cells[i] = []string{render.Bad(t.Glyphs.Fail, t), r.check.GetTitle(), render.Bad("The repair failed", t)}
				case r.repair != nil:
					cells[i] = []string{render.Good(t.Glyphs.Success, t), r.check.GetTitle(), render.Good("Repaired: ", t) + r.repair.GetSaid()}
				default:
					cells[i] = []string{findingMark(r.finding, t), r.check.GetTitle(), r.finding.GetText()}
				}
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			r := rows[i]
			if r.repair != nil {
				return []string{strs.Filled(r.repair.GetError(), r.repair.GetSaid())}
			}
			t := s.kit.Env.Theme
			found := []string{strs.Full(r.finding.GetText())}
			if detail := r.finding.GetDetail(); detail != "" {
				found = append(found, render.Dim(detail, t))
			}
			var fix, dismissed []string
			if text := r.finding.GetFix(); text != "" && r.finding.GetStatus() != doctorv1.Status_STATUS_GOOD {
				fix = []string{text}
			}
			if r.finding.GetDismissed() {
				dismissed = []string{render.Dim("Dismissed. The doctor no longer counts it.", t)}
			}
			return render.Blocks(found, fix, dismissed)
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(rows) {
				return nil
			}
			return []render.Fact{{Label: "Check", Value: rows[i].check.GetName()}, {Label: "Reference", Value: rows[i].finding.GetRef()}}
		},
		Empty: func() string { return tui.Waiting(!running, failed, "No problems found.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			hints := []wm.Hint{{Action: "hub.refresh", Label: "again"}}
			if i >= 0 && i < len(rows) && rows[i].finding != nil {
				if rows[i].finding.GetRepairable() && !rows[i].finding.GetDismissed() {
					hints = append([]wm.Hint{{Action: "hub.use", Label: "repair"}}, hints...)
				}
				if status := rows[i].finding.GetStatus(); status == doctorv1.Status_STATUS_WARN || status == doctorv1.Status_STATUS_FAIL {
					hints = append(hints, wm.Hint{Action: "hub.remove", Label: "dismiss"})
				}
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].finding == nil || !rows[i].finding.GetRepairable() || rows[i].finding.GetDismissed() {
					return nil
				}
				return run(&doctorv1.RunRequest{Profile: s.profile, Finding: rows[i].finding.GetRef()}, "Repairing...")
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].finding == nil {
					return nil
				}
				finding := rows[i].finding
				restore := finding.GetDismissed()
				return tui.Call(s.hub, func() (*doctorv1.DismissResponse, error) {
					return s.doctor.Dismiss(s.kit.Env.Ctx, &doctorv1.DismissRequest{Profile: s.profile, Ref: finding.GetRef(), Restore: restore})
				}, func(*doctorv1.DismissResponse) tea.Cmd { return again() })
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return again() },
		},
	})
	expanded := view.ToggleDetail()
	return tea.Batch(expanded, s.hub.Push(view), again())
}

// findingMark returns a doctor finding's mark in its color, from the theme's glyphs like the doctor's own page.
func findingMark(f *doctorv1.Finding, t theme.Theme) string {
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
