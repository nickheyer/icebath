package app

import (
	"errors"
	"slices"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/lines"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Tracks an in-progress or completed server installation job.
type installing struct {
	p       *page
	title   string
	request *lspv1.InstallRequest
	outcome *lspv1.Outcome
}

// Starts a streaming install job for a single server.
func (p *page) install(id string) tea.Cmd {
	return p.run("Install "+id, &lspv1.InstallRequest{Server: id})
}

// Confirms downloading installable servers and streams installation progress.
func (p *page) installAll(l *cards.List) tea.Cmd {
	n := 0
	for _, srv := range p.status.GetServers() {
		if srv.GetInstallable() {
			n++
		}
	}
	run := func() tea.Cmd { return p.run("Install all", &lspv1.InstallRequest{All: true}) }
	if n == 0 {
		return run()
	}
	l.Confirm(cards.Question{Text: "Install " + strs.Count(n, "language server") + " automatically? Downloads are stored in the " +
		"profile folder and may take a few minutes.", Verb: "Install"}, run)
	return nil
}

// Runs an installation stream in a background job view and refreshes the server list afterward.
func (p *page) run(title string, request *lspv1.InstallRequest) tea.Cmd {
	request.Profile = p.profile
	in := &installing{p: p, title: title, request: request}
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		stream, err := p.service.Install(p.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		stdout := lines.New(func(line string) { out.Line(line, tui.TonePlain) })
		defer stdout.Flush()
		ended := false
		// Fatal error sent when installation could not start.
		failure := ""
		outcome := tui.Stream(stream.Receive, func(event *lspv1.InstallEvent, _ *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *lspv1.InstallEvent_Out:
				stdout.WriteString(kind.Out)
			case *lspv1.InstallEvent_Err:
				failure = kind.Err
			case *lspv1.InstallEvent_Outcome:
				in.outcome = kind.Outcome
			case *lspv1.InstallEvent_ExitCode:
				stdout.Flush()
				ended = true
			}
		})
		switch {
		case outcome.Err != nil:
			return outcome
		case in.outcome == nil && failure != "":
			return tui.Outcome{Err: errors.New(failure)}
		case !ended:
			return tui.Outcome{Err: errors.New("Installation ended without a result.")}
		case in.outcome == nil:
			return tui.Outcome{Err: errors.New("Installation ended without a result.")}
		}
		return in.told()
	}, p.load)
}

// Builds the job outcome summary and result list view.
func (in *installing) told() tui.Outcome {
	told := in.outcome
	needs := told.GetNeeds()
	held := 0
	for _, need := range needs {
		held += len(need.GetServers())
	}
	outcome := tui.Outcome{Result: func() wm.Card { return in.result() }}
	switch {
	case held == 0:
		outcome.Note = told.GetDone()
	// Manual installation instructions are informational rather than errors.
	case !in.request.GetAll() && needs[0].GetByHand():
		outcome.Note, outcome.Info = needs[0].GetText(), true
	case !in.request.GetAll():
		outcome.Note, outcome.Problems = needs[0].GetText(), true
	case told.GetDone() == "":
		outcome.Note, outcome.Problems = "No language server could be installed.", true
	default:
		outcome.Note = told.GetDone() + " " + strs.Count(held, "other server") + " could not be installed."
	}
	return outcome
}

// Builds the post-install summary view listing installed paths, missing prerequisites, and related settings.
func (in *installing) result() *cards.List {
	p, told := in.p, in.outcome
	t := p.kit.Env.Theme
	var keys []string
	for _, need := range told.GetNeeds() {
		if key := need.GetSetting(); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	// Settings surfaced to resolve missing prerequisites.
	var fixes []*configv1.Setting
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   in.title,
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen + ":installed:" + in.request.GetServer(),
		Context: cards.HubContext,
		Primary: "hub.use",
		// Show installed binary paths and missing prerequisites in the intro header.
		Intro: func() []string {
			cur := p.kit.Env.Theme
			var intro []string
			for _, done := range told.GetInstalled() {
				if !done.GetAlready() && done.GetPath() != "" {
					intro = append(intro, render.Dim(render.CleanLine(done.GetServer())+" runs from "+render.CleanLine(done.GetPath())+".", cur))
				}
			}
			for _, need := range told.GetNeeds() {
				if need.GetByHand() {
					intro = append(intro, render.CleanLine(need.GetText()))
					continue
				}
				intro = append(intro, render.Warm(render.CleanLine(need.GetText()), cur))
			}
			return intro
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			fixes = nil
			for _, key := range keys {
				if setting := p.options.Setting(key); setting != nil {
					fixes = append(fixes, setting)
				}
			}
			cells := make([][]string, len(fixes))
			for i, setting := range fixes {
				cells[i] = p.options.Cells(setting)
			}
			return cells
		},
		Detail: func(i int) []string { return p.options.Detail(fixes[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(fixes[i]) },
		Empty:  func() string { return "" },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(fixes) {
				return nil
			}
			return p.options.Hints(fixes[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(_ *cards.List, i int) tea.Cmd { return p.options.Change(fixes[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return p.options.Reset(l, fixes[i]) },
		},
	})
	if len(keys) > 0 {
		list.ToggleDetail()
	}
	p.options.Watch(list)
	return list
}
