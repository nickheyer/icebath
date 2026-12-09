package app

import (
	"strings"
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

// kinds maps each run kind to its label on screen
var kinds = map[packagesv1.Kind]string{packagesv1.Kind_KIND_INSTALL: "Install", packagesv1.Kind_KIND_REMOVE: "Remove",
	packagesv1.Kind_KIND_CHECK: "Check", packagesv1.Kind_KIND_UPDATE: "Update", packagesv1.Kind_KIND_PIN: "Pin", packagesv1.Kind_KIND_CLEAN: "Clean"}

// ended returns one word for how a run ended
func ended(run *packagesv1.Run, t theme.Theme) string {
	switch {
	case run.GetFinished() == nil:
		return render.Warm("Unfinished", t)
	case run.GetOk():
		return render.Good("Worked", t)
	}
	return render.Bad("Failed", t)
}

// about returns the programs that a run covered on one line, or All programs when the run has no program names
func about(run *packagesv1.Run) string {
	if names := run.GetNames(); len(names) > 0 {
		return strs.And(names)
	}
	return "All programs"
}

// history opens the page with the past runs for the profile, newest first, and reads the runs when the page opens. Opening a run shows what
// it did. The page builds one row per run after the read and builds the rows again only when the look or the day changes. A run from today
// shows its time, and an older run shows its date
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
			for i, run := range runs {
				made[i] = []string{kinds[run.GetKind()], strs.When(run.GetStarted().AsTime()), ended(run, t), render.Dim(about(run), t)}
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
	note := p.hub.Busy("Reading the past runs...")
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

// run opens the page for one run: how it ended, its warnings and refusal, then each step. Opening a step that has a log shows that log
func (p *page) run(run *packagesv1.Run) tea.Cmd {
	t := p.kit.Env.Theme
	steps := run.GetSteps()
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   kinds[run.GetKind()],
		Key:     Screen + ":run:" + run.GetStarted().AsTime().String(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			var lines []string
			for _, warning := range run.GetWarnings() {
				lines = append(lines, render.Warm(warning, t))
			}
			if refusal := run.GetRefusal(); refusal != "" {
				lines = append(lines, render.Bad(refusal, t))
			}
			return lines
		},
		IntroFacts: func() []render.Fact {
			return []render.Fact{{Label: "Programs", Value: strs.Capital(about(run))}, {Label: "Started", Value: strs.When(run.GetStarted().AsTime())}}
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			cells := make([][]string, len(steps))
			for i, step := range steps {
				mark := render.Good(t.Glyphs.Success, t)
				if !step.GetOk() {
					mark = render.Bad(t.Glyphs.Error, t)
				}
				cells[i] = []string{mark, step.GetName(), render.Dim(step.GetDetail(), t)}
			}
			return cells
		},
		Detail: func(i int) []string { return []string{strs.Full(steps[i].GetDetail())} },
		Facts: func(i int) []render.Fact {
			return []render.Fact{{Label: "Time", Value: strs.When(steps[i].GetAt().AsTime())}, {Label: "Log", Value: steps[i].GetLog()}}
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

// log opens the page with the full output from a step log. It reads the log with a spinner when the page opens, wraps the lines once for
// each new width, and has a key that copies the log path
func (p *page) log(name, path string) tea.Cmd {
	var lines, fitted []string
	width := 0
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   name + " log",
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
				return tea.Batch(clip.Copy(path), p.hub.Done("Copied where the log is kept."))
			},
		},
	})
	note := p.hub.Busy("Reading the log...")
	read := tui.Async(func() func() tea.Cmd {
		reply, err := p.service.Log(p.kit.Env.Ctx, &packagesv1.LogRequest{Profile: p.profile, Path: path})
		return func() tea.Cmd {
			p.hub.Over(note)
			fitted = nil
			if err != nil {
				// The page stays empty, because the toast says why the log could not be read
				return p.hub.Fail("The log could not be read: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")
			}
			lines = strings.Split(strings.TrimRight(strings.ReplaceAll(reply.GetText(), "\r\n", "\n"), "\n"), "\n")
			return nil
		}
	})
	return tea.Batch(p.hub.Push(view), read)
}
