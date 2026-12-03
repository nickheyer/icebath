// The page of the Codex app: the codex program and installing it, the providers of the profile and which of them Codex runs, Codex's own
// sign-in, the app servers running for sessions, Codex's own plugins and MCP servers, and the options of the area
package app

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	codexappserverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Headings of the page
const (
	providersGroup = "Providers"
	signInGroup    = "Codex's own sign-in"
	optionsGroup   = "Options"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := codexappserverv1connect.NewCodexAppServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    codexappconfig.Screen,
		Group: tui.GroupModels,
		Order: 70,
		Title: "Codex app",
		Short: "Have the Codex program do the agent's work",
		Slash: []string{codexappconfig.Screen},
		Usage: "[@profile]",
		Area:  codexappconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open()
		},
	}}
}

// The page on one profile
type page struct {
	kit      *tui.Kit
	service  codexappserverv1connect.CodexAppServiceClient
	settings configv1connect.ConfigServiceClient
	// Profile the page was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *codexappserverv1.StatusResponse
	loaded  bool
	err     error
	// Codex's own account as last read, nil until read, and why it could not be
	account *codexappserverv1.AccountResponse
	unread  string
	// Rows as last listed
	rows []row
	// Reads of the standing asked for and the newest taken, so a read that answers after a later one is dropped
	asked, heard int
}

// Row of the page: the program, a provider, Codex's own account or something done to it, the app servers, Codex's own extras, an option
// or the row of the advanced options
type row struct {
	program  bool
	provider *codexappserverv1.Provider
	account  bool
	act      *act
	live     bool
	extras   bool
	setting  *configv1.Setting
	advanced bool
}

// Something a row does, its name, what it does and the word on its button
type act struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Codex app",
		Glyph:   t.Glyphs.Models,
		Key:     codexappconfig.Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   p.intro,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			p.rows, advanced = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r, advanced)
			}
			return cells
		},
		Group:  func(i int) string { return p.group(p.rows[i]) },
		Detail: func(i int) []string { return p.detail(p.rows[i], p.list.Cut(i, 2)) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		Hints:  func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return p.use(l, p.rows[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := p.rows[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the Codex app...")
				return tea.Batch(p.read(func() tea.Cmd {
					p.hub.Quiet()
					return nil
				}), p.options.Load(nil))
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(codexappconfig.Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.options.Load(nil), p.read(nil))
}

// Whether the profile signs Codex in with Codex's own sign-in, as last read
func (p *page) own() bool {
	return p.status.GetSignIn() == codexappconfig.ByCodex
}

// What the page is, then in the warm colour what keeps Codex from running
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	lines := []string{"The Codex program does the agent's work for the providers you set to it, with icebath's tools beside its own."}
	if problem := p.status.GetProblem(); problem != "" {
		lines = append(lines, render.Warm(strs.Full(problem), t))
	}
	if p.own() && p.account != nil && !p.account.GetSigned() {
		lines = append(lines, render.Warm("Codex is not signed in. Sign in below, or set Sign-in to the provider's account.", t))
	}
	return lines
}

// Reads how the Codex app stands, the program looked at, then runs then; with Codex's own sign-in its account is read too
func (p *page) read(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		status, err := p.service.Status(ctx, &codexappserverv1.StatusRequest{Profile: p.profile, Look: true})
		var account *codexappserverv1.AccountResponse
		unread := ""
		if err == nil && status.GetSignIn() == codexappconfig.ByCodex && status.GetProblem() == "" {
			var failure error
			if account, failure = p.service.Account(ctx, &codexappserverv1.AccountRequest{Profile: p.profile}); failure != nil {
				unread = tui.Reason(failure)
			}
		}
		return func() tea.Cmd {
			if at > p.heard {
				p.heard = at
				p.err, p.loaded = err, true
				if err == nil {
					p.status, p.account, p.unread = status, account, unread
				}
				p.list.Refresh()
			}
			if then != nil {
				return then()
			}
			return nil
		}
	})
}

// Rows of the page once read: the program, the providers, Codex's own sign-in while the profile uses it, the app servers, Codex's own
// extras, then the options and the row of the advanced ones; and the cells of that row when there is one
func (p *page) order() ([]row, []string) {
	if p.status == nil {
		return nil, nil
	}
	rows := []row{{program: true}}
	for _, provider := range p.status.GetProviders() {
		rows = append(rows, row{provider: provider})
	}
	if p.own() {
		rows = append(rows, row{account: true})
		for _, a := range p.acts() {
			rows = append(rows, row{act: a})
		}
	}
	rows = append(rows, row{live: true}, row{extras: true})
	everyday, _ := p.options.Section(codexappconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	advanced, _, ok := p.options.Advanced(codexappconfig.Key)
	if ok {
		rows = append(rows, row{advanced: true})
	}
	return rows, advanced
}

// What is done to Codex's own sign-in: signing in, in a browser or by a code, and signing out while signed in
func (p *page) acts() []*act {
	if p.account == nil {
		return nil
	}
	out := []*act{
		{"Sign in", "Opens the sign-in of ChatGPT for Codex in a browser on this computer.", "sign in", func(*cards.List) tea.Cmd { return p.signIn(false) }},
		{"Sign in by code", "Gives a code to type at a page you open on any device, for a computer with no browser.", "sign in",
			func(*cards.List) tea.Cmd { return p.signIn(true) }},
	}
	if p.account.GetSigned() {
		out = append(out, &act{"Sign out", "Signs Codex out. Sessions on the Codex app can't go on until it is signed in again.", "sign out", p.signOut})
	}
	return out
}

func (p *page) group(r row) string {
	switch {
	case r.provider != nil:
		return providersGroup
	case r.account, r.act != nil:
		return signInGroup
	case r.setting != nil, r.advanced:
		return optionsGroup
	}
	return ""
}

func (p *page) cells(r row, advanced []string) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.program:
		switch {
		case p.status.GetProblem() != "" && p.status.GetProgram() == "":
			return []string{"Program", "", render.Bad("Not installed", t)}
		case p.status.GetProblem() != "":
			return []string{"Program", "", render.Bad("Codex "+p.status.GetVersion()+", too old", t)}
		}
		return []string{"Program", "", "Codex " + p.status.GetVersion()}
	case r.provider != nil:
		if r.provider.GetOn() {
			return []string{r.provider.GetTitle(), "", render.Good("On", t)}
		}
		return []string{r.provider.GetTitle(), "", "Off"}
	case r.account:
		switch {
		case p.account == nil && p.unread != "":
			return []string{"Account", "", render.Bad("Not read", t)}
		case p.account == nil:
			return []string{"Account", "", ""}
		case !p.account.GetSigned():
			return []string{"Account", "", render.Warm("Signed out", t)}
		}
		return []string{"Account", "", strs.Filled(p.account.GetEmail(), "Signed in")}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	case r.live:
		live := len(p.status.GetLive())
		if live == 0 {
			return []string{"App servers", opens, "None running"}
		}
		return []string{"App servers", opens, fmt.Sprintf("%d running", live)}
	case r.extras:
		return []string{"Plugins and MCP servers", opens, ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return advanced
}

// Lines under the list about the row in hand, never what the row or the first line says
func (p *page) detail(r row, cut bool) []string {
	t := p.kit.Env.Theme
	switch {
	case r.program:
		var lines []string
		if problem := p.status.GetProblem(); problem != "" {
			lines = append(lines, render.Bad(strs.Full(problem), t))
		}
		if program := p.status.GetProgram(); program != "" {
			where := "Runs from " + program + "."
			if p.status.GetManaged() {
				where = "Runs from " + program + ", which icebath installed."
			}
			lines = append(lines, where)
		}
		lines = append(lines, render.Dim("Codex "+p.status.GetLeast()+" or later. Install puts in the release icebath was made with.", t),
			render.Dim("Codex keeps its threads in "+p.status.GetFolder()+".", t))
		return lines
	case r.provider != nil:
		if r.provider.GetOn() {
			return []string{"Codex does the work of " + r.provider.GetTitle() + " in every session of the profile.",
				render.Dim("Turning it off has icebath's own agent do it again from the next message.", t)}
		}
		return []string{"icebath's own agent does the work of " + r.provider.GetTitle() + ".",
			render.Dim("Turning it on has Codex do it from the next message, reaching the model over the OpenAI responses API.", t)}
	case r.account:
		return p.accountLines()
	case r.act != nil:
		return []string{r.act.about}
	case r.live:
		return []string{"The app servers of Codex running for sessions of the profile, one for each session.",
			render.Dim("One that serves nothing for as long as Idle stop says ends by itself.", t)}
	case r.extras:
		return []string{"The plugins and MCP servers Codex brings of its own, as Codex lists them."}
	case r.setting != nil:
		return p.options.Detail(r.setting, cut)
	}
	return []string{"Settings of the Codex app that few people change."}
}

// What is known of Codex's own account: who is signed in, on what plan, and how much of each limit is used
func (p *page) accountLines() []string {
	t := p.kit.Env.Theme
	switch {
	case p.account == nil && p.unread != "":
		return []string{render.Bad(strs.Full(p.unread), t)}
	case p.account == nil:
		return []string{"Codex's own sign-in, which it keeps in its folder."}
	case !p.account.GetSigned():
		return []string{"Codex is not signed in, so sessions on the Codex app can't run.", render.Dim("Sign in below.", t)}
	}
	var lines []string
	switch {
	case p.account.GetKind() == "apiKey":
		lines = append(lines, "Signed in with an API key.")
	case p.account.GetPlan() != "":
		lines = append(lines, "Signed in to ChatGPT "+p.account.GetPlan()+".")
	default:
		lines = append(lines, "Signed in to ChatGPT.")
	}
	for _, limit := range p.account.GetLimits() {
		line := fmt.Sprintf("%d%% of the limit used", limit.GetUsed())
		if minutes := limit.GetMinutes(); minutes > 0 {
			line = fmt.Sprintf("%d%% of the limit of %s used", limit.GetUsed(), strs.Span(time.Duration(minutes)*time.Minute))
		}
		if resets := limit.GetResets(); resets != nil {
			line += ", starting again " + resets.AsTime().Local().Format("Jan 2 15:04")
		}
		lines = append(lines, render.Dim(line+".", t))
	}
	return lines
}

func (p *page) hints(i int) []wm.Hint {
	if i < 0 || i >= len(p.rows) {
		return nil
	}
	switch r := p.rows[i]; {
	case r.program && p.status.GetProblem() != "" && p.status.GetProgram() == "":
		return []wm.Hint{{Action: "hub.use", Label: "install"}}
	case r.program:
		return []wm.Hint{{Action: "hub.use", Label: "update"}}
	case r.provider != nil && r.provider.GetOn():
		return []wm.Hint{{Action: "hub.use", Label: "turn off"}}
	case r.provider != nil:
		return []wm.Hint{{Action: "hub.use", Label: "turn on"}}
	case r.account:
		return []wm.Hint{{Action: "hub.use", Label: "read"}}
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}}
	case r.setting != nil:
		return p.options.Hints(r.setting)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.program:
		return p.install()
	case r.provider != nil:
		return p.turn(r.provider)
	case r.account:
		p.hub.Busy("Reading Codex's sign-in...")
		return p.read(func() tea.Cmd {
			p.hub.Quiet()
			return nil
		})
	case r.act != nil:
		return r.act.run(l)
	case r.live:
		return p.servers()
	case r.extras:
		return p.extras()
	case r.setting != nil:
		return p.options.Change(r.setting)
	}
	_, open, _ := p.options.Advanced(codexappconfig.Key)
	return open()
}

// Installs Codex, or updates it to the release icebath was made with
func (p *page) install() tea.Cmd {
	p.hub.Busy("Installing Codex...")
	return tui.Call(p.hub, func() (*codexappserverv1.InstallResponse, error) {
		return p.service.Install(p.kit.Env.Ctx, &codexappserverv1.InstallRequest{Profile: p.profile})
	}, func(done *codexappserverv1.InstallResponse) tea.Cmd {
		return p.read(func() tea.Cmd {
			return p.hub.Done("Codex " + done.GetVersion() + " is installed at " + done.GetProgram() + ".")
		})
	})
}

// Has the provider run on the Codex app, or on icebath's own agent again
func (p *page) turn(provider *codexappserverv1.Provider) tea.Cmd {
	on := !provider.GetOn()
	if on {
		p.hub.Busy("Putting " + provider.GetTitle() + " on the Codex app...")
	} else {
		p.hub.Busy("Taking " + provider.GetTitle() + " off the Codex app...")
	}
	return tui.Call(p.hub, func() (*codexappserverv1.UseResponse, error) {
		return p.service.Use(p.kit.Env.Ctx, &codexappserverv1.UseRequest{Profile: p.profile, Provider: provider.GetName(), On: on})
	}, func(done *codexappserverv1.UseResponse) tea.Cmd {
		return p.read(func() tea.Cmd { return p.hub.Done(done.GetNote()) })
	})
}

// Starts a sign-in of Codex's own: the page to open is copied, and the code to type there said, while Codex waits for it to finish
func (p *page) signIn(device bool) tea.Cmd {
	p.hub.Busy("Starting the sign-in...")
	return tui.Call(p.hub, func() (*codexappserverv1.SignInResponse, error) {
		return p.service.SignIn(p.kit.Env.Ctx, &codexappserverv1.SignInRequest{Profile: p.profile, Device: device})
	}, func(started *codexappserverv1.SignInResponse) tea.Cmd {
		told := "Open " + started.GetUrl() + " in a browser on this computer, copied for you. Refresh once you signed in."
		if code := started.GetCode(); code != "" {
			told = "Open " + started.GetUrl() + ", copied for you, and type " + code + " there. Refresh once you signed in."
		}
		return tea.Batch(clip.Copy(started.GetUrl()), p.hub.Done(told))
	})
}

// Asks before Codex is signed out, then signs it out
func (p *page) signOut(l *cards.List) tea.Cmd {
	l.Confirm(cards.Question{Text: "Sign Codex out? Sessions on the Codex app can't go on until it is signed in again.", Verb: "Sign out"},
		func() tea.Cmd {
			p.hub.Busy("Signing Codex out...")
			return tui.Call(p.hub, func() (*codexappserverv1.SignOutResponse, error) {
				return p.service.SignOut(p.kit.Env.Ctx, &codexappserverv1.SignOutRequest{Profile: p.profile})
			}, func(*codexappserverv1.SignOutResponse) tea.Cmd {
				return p.read(func() tea.Cmd { return p.hub.Done("Codex is signed out.") })
			})
		})
	return nil
}

// Lists the app servers running for sessions of the profile
func (p *page) servers() tea.Cmd {
	t := p.kit.Env.Theme
	live := p.status.GetLive()
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "App servers",
		Glyph:   t.Glyphs.Server,
		Key:     codexappconfig.Screen + ":servers",
		Context: cards.HubContext,
		Intro: func() []string {
			return []string{"The app servers of Codex running for sessions of the profile, one for each session."}
		},
		Columns: []render.Column{{Title: "Session"}, {Title: "Model", Flex: 1}, {Title: "State"}},
		Rows: func() [][]string {
			rows := make([][]string, len(live))
			for i, server := range live {
				state := render.Dim("idle", t)
				if server.GetWorking() {
					state = render.Good("working", t)
				}
				rows[i] = []string{strs.Head(server.GetSession(), 8), server.GetModel(), state}
			}
			return rows
		},
		Detail: func(i int) []string {
			server := live[i]
			lines := []string{fmt.Sprintf("Process %d, thread %s.", server.GetPid(), server.GetThread())}
			if window := server.GetWindow(); window > 0 {
				lines = append(lines, render.Dim(fmt.Sprintf("Its last request held %d%% of the model's window.", server.GetTokens()*100/window), t))
			}
			if compactions := server.GetCompactions(); compactions > 0 {
				lines = append(lines, render.Dim("Codex shortened the thread "+strs.Count(int(compactions), "time")+" here.", t))
			}
			if served := server.GetServed(); served != nil {
				lines = append(lines, render.Dim("Last served a request at "+served.AsTime().Local().Format("15:04")+".", t))
			}
			return lines
		},
		Empty: func() string { return "No app server runs for a session of the profile." },
	})
	list.ToggleDetail()
	return p.hub.Push(list)
}

// Lists Codex's own plugins and MCP servers, read from Codex
func (p *page) extras() tea.Cmd {
	p.hub.Busy("Asking Codex what it brings...")
	return tui.Call(p.hub, func() (*codexappserverv1.ExtrasResponse, error) {
		return p.service.Extras(p.kit.Env.Ctx, &codexappserverv1.ExtrasRequest{Profile: p.profile})
	}, func(extras *codexappserverv1.ExtrasResponse) tea.Cmd {
		p.hub.Quiet()
		t := p.kit.Env.Theme
		type entry struct{ name, kind, state, about string }
		var entries []entry
		for _, plugin := range extras.GetPlugins() {
			state := "Off"
			if plugin.GetEnabled() {
				state = render.Good("On", t)
			}
			entries = append(entries, entry{plugin.GetName(), "Plugin", state, "From the marketplace " + plugin.GetMarketplace() + "."})
		}
		for _, server := range extras.GetServers() {
			state := strs.Filled(server.GetState(), server.GetAuth())
			about := "Offers " + strs.Count(int(server.GetTools()), "tool") + "."
			if failure := server.GetFailure(); failure != "" {
				state, about = render.Bad("Failed", t), strs.Full(failure)
			}
			entries = append(entries, entry{server.GetName(), "MCP server", state, about})
		}
		list := cards.NewList(p.kit.Env, cards.ListSpec{
			Title:   "Plugins and MCP servers",
			Glyph:   t.Glyphs.MCP,
			Key:     codexappconfig.Screen + ":extras",
			Context: cards.HubContext,
			Intro: func() []string {
				lines := []string{"What Codex brings of its own beside icebath's tools, set up in Codex."}
				if problem := extras.GetProblem(); problem != "" {
					lines = append(lines, render.Warm(problem, t))
				}
				return lines
			},
			Columns: []render.Column{{Title: "Name", Flex: 1}, {Title: "Kind"}, {Title: "State"}},
			Rows: func() [][]string {
				rows := make([][]string, len(entries))
				for i, e := range entries {
					rows[i] = []string{e.name, render.Dim(e.kind, t), e.state}
				}
				return rows
			},
			Detail: func(i int) []string { return []string{entries[i].about} },
			Empty:  func() string { return "Codex brings no plugin or MCP server of its own." },
		})
		list.ToggleDetail()
		return p.hub.Push(list)
	})
}
