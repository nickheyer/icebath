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

// installing is an install that ran: the request and the outcome.
type installing struct {
	p       *page
	title   string
	request *lspv1.InstallRequest
	outcome *lspv1.Outcome
}

// install installs one server on a page that follows the install output.
func (p *page) install(id string) tea.Cmd {
	return p.run("Install "+id, &lspv1.InstallRequest{Server: id})
}

// installAll asks before icebath downloads the servers it can install, then installs them on a page that follows the output and ends with
// the installed servers and what the other servers need. When icebath has no server to download, it skips the question and runs at once.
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
	l.Confirm(cards.Question{Text: "icebath installs " + strs.Count(n, "language server") + " automatically. They download into the " +
		"profile's folder, which can take a few minutes.", Verb: "Install"}, run)
	return nil
}

// run runs an install on a job page pushed on the hub. The install continues when the user closes the page. At the end, the result list
// replaces an open page, or the note reports the result when the page is closed. The page reads the servers again either way.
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
		// failure is the reason the install could not run at all. The server sends it instead of an outcome.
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

// told returns the install job outcome: the result list that replaces the job page, and the note that shows after the user closes the
// page.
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
	// A server that the user must install by hand did not fail, so the note explains the steps as info.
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

// result lists the install result: the path for each newly installed server, then each requirement that the other servers have, listed
// once with the servers that it blocks. Rows under that intro show the settings that can meet a requirement another way.
func (in *installing) result() *cards.List {
	p, told := in.p, in.outcome
	t := p.kit.Env.Theme
	var keys []string
	for _, need := range told.GetNeeds() {
		if key := need.GetSetting(); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	// fixes has the settings from the last read, refreshed on each paint.
	var fixes []*configv1.Setting
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   in.title,
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen + ":installed:" + in.request.GetServer(),
		Context: cards.HubContext,
		Primary: "hub.use",
		// The job outcome note already lists the installed servers, so the intro shows the path for each new server and what the other
		// servers need.
		Intro: func() []string {
			var intro []string
			// The path for each newly installed server
			for _, done := range told.GetInstalled() {
				if !done.GetAlready() && done.GetPath() != "" {
					intro = append(intro, render.Dim(done.GetServer()+" runs from "+done.GetPath()+".", t))
				}
			}
			for _, need := range told.GetNeeds() {
				if need.GetByHand() {
					intro = append(intro, need.GetText())
					continue
				}
				intro = append(intro, render.Warm(need.GetText(), t))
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
