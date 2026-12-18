package app

import (
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// kinds maps run kinds to display labels.
var kinds = sync.OnceValue(func() map[packagesv1.Kind]string {
	return map[packagesv1.Kind]string{packagesv1.Kind_KIND_INSTALL: "Install", packagesv1.Kind_KIND_REMOVE: "Remove",
		packagesv1.Kind_KIND_CHECK: "Check", packagesv1.Kind_KIND_UPDATE: "Update", packagesv1.Kind_KIND_PIN: "Pin", packagesv1.Kind_KIND_CLEAN: "Clean"}
})

// ended formats a run's completion status.
func ended(run *packagesv1.Run, t theme.Theme) string {
	switch {
	case run.GetFinished() == nil:
		return render.Warm("Unfinished", t)
	case run.GetOk():
		return render.Good("Succeeded", t)
	}
	return render.Bad("Failed", t)
}

// about summarizes the programs targeted by a run.
func about(run *packagesv1.Run) string {
	if names := run.GetNames(); len(names) > 0 {
		return strs.And(names)
	}
	return "All programs"
}

// history opens the profile's run history view, caching formatted rows until the theme or calendar day changes.
func (p *page) history() tea.Cmd {
	var runs []*packagesv1.Run
	loaded := false
	var failure error
	var made [][]string
	var look theme.ID
	day := -1
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "History",
		Key:     Screen + ":history",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Rows: func() [][]string {
			t, now := p.kit.Env.Theme, time.Now()
			today := now.Year()*1000 + now.YearDay()
			if made != nil && look == t.ID() && day == today {
				return made
			}
			made, look, day = make([][]string, len(runs)), t.ID(), today
			named := kinds()
			for i, run := range runs {
				made[i] = []string{named[run.GetKind()], strs.When(run.GetStarted().AsTime()), ended(run, t), render.Dim(about(run), t)}
			}
			return made
		},
		Empty: func() string {
			return tui.Waiting(loaded, failure, "No runs yet.")
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(runs) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return p.run(runs[i]) },
		},
	})
	note := p.hub.Busy("Loading run history...")
	read := tui.Async(func() func() tea.Cmd {
		reply, err := p.service.History(p.kit.Env.Ctx, &packagesv1.HistoryRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.hub.Over(note)
			loaded, failure, runs, made = true, err, reply.GetRuns(), nil
			view.Refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
	return tea.Batch(p.hub.Push(view), read)
}

// run opens the detail view for a single run, showing warnings, errors, and individual steps.
func (p *page) run(run *packagesv1.Run) tea.Cmd {
	steps := run.GetSteps()
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   kinds()[run.GetKind()],
		Key:     Screen + ":run:" + run.GetStarted().AsTime().String(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			t := p.kit.Env.Theme
			var lines []string
			for _, warning := range run.GetWarnings() {
				lines = append(lines, render.Warm(render.CleanLine(warning), t))
			}
			if refusal := run.GetRefusal(); refusal != "" {
				lines = append(lines, render.Bad(render.CleanLine(refusal), t))
			}
			return lines
		},
		IntroFacts: func() []render.Fact {
			return []render.Fact{{Label: "Programs", Value: strs.Capital(render.CleanLine(about(run)))}, {Label: "Started", Value: strs.When(run.GetStarted().AsTime())}}
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			t := p.kit.Env.Theme
			cells := make([][]string, len(steps))
			for i, step := range steps {
				mark := render.Good(t.Glyphs.Success, t)
				if !step.GetOk() {
					mark = render.Bad(t.Glyphs.Error, t)
				}
				cells[i] = []string{mark, render.CleanLine(step.GetName()), render.Dim(render.CleanLine(step.GetDetail()), t)}
			}
			return cells
		},
		Detail: func(i int) []string { return strings.Split(strs.Full(render.Clean(steps[i].GetDetail())), "\n") },
		Facts: func(i int) []render.Fact {
			return []render.Fact{{Label: "Time", Value: strs.When(steps[i].GetAt().AsTime())}, {Label: "Log", Value: render.CleanLine(steps[i].GetLog())}}
		},
		Empty: func() string { return "No steps yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(steps) || steps[i].GetLog() == "" {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "log"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if steps[i].GetLog() == "" {
					return nil
				}
				return p.log(steps[i].GetName(), steps[i].GetLog())
			},
		},
	})
	return p.hub.Push(view)
}

// log opens a step log viewer, wrapping lines to the viewport width and supporting path copying.
func (p *page) log(name, path string) tea.Cmd {
	var lines, fitted []string
	width := 0
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   render.CleanLine(name) + " log",
		Key:     Screen + ":log:" + path,
		Context: logContext,
		Fitted:  true,
		Lines: func(w int) []string {
			if w != width || fitted == nil {
				width, fitted = w, nil
				for _, line := range lines {
					fitted = append(fitted, strings.Split(render.Wrap(render.Untab(line), w), "\n")...)
				}
			}
			return fitted
		},
		Hints: func(*cards.Page) []wm.Hint { return []wm.Hint{{Action: "programs.path", Label: "copy"}} },
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"programs.path": func(*cards.Page) tea.Cmd {
				return tea.Batch(clip.Copy(path), p.hub.Done("Copied log path."))
			},
		},
	})
	note := p.hub.Busy("Loading log...")
	read := tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Log(p.kit.Env.Ctx, &packagesv1.LogRequest{Profile: p.profile, Path: path})
		return func() tea.Cmd {
			p.hub.Over(note)
			fitted = nil
			if err != nil {
				// Leave the view empty because the toast displays the read error.
				return p.hub.Fail("Could not read log: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")
			}
			lines = strings.Split(strings.TrimRight(render.Clean(reply.GetText()), "\n"), "\n")
			return nil
		}
	})
	return tea.Batch(p.hub.Push(view), read)
}
