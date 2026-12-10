// The Codex app page: the codex program and its install, the profile providers and which of them Codex runs, the Codex sign-in, the app
// servers that run for sessions, the Codex plugins and MCP servers, and the area options
package app

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	codexappserverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The page group headings
const (
	providersGroup = "Providers"
	signInGroup    = "Codex's own sign-in"
	optionsGroup   = "Options"
)

// PageTitle is the provider subpage title for Codex app under OpenAI in /providers.
const PageTitle = "Codex app"

type connector struct{}

func Register(connectors *providerapp.Registry) {
	connectors.Register(connector{})
}

func (connector) Connectors(conn *connect.Client) []providerapp.Connector {
	service := codexappserverv1connect.NewCodexAppServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []providerapp.Connector{{
		Spec: "openai",
		Pages: []providerapp.Page{{
			Title: PageTitle,
			About: "Run agent sessions through Codex",
			Keys:  []string{codexappconfig.Key + "."},
			Open: func(kit *tui.Kit, hub *cards.Hub, name string, _ *providerv1.Provider) tea.Cmd {
				return (&page{kit: kit, service: service, settings: settings, profile: name}).openIn(hub)
			},
		}},
	}}
}

// The page on one profile
type page struct {
	kit      *tui.Kit
	service  codexappserverv1connect.CodexAppServiceClient
	settings configv1connect.ConfigServiceClient
	// profile is the profile for the page. Empty means the active profile
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *codexappserverv1.StatusResponse
	loaded  bool
	err     error
	// account is the Codex account from the last read, or nil until a read finishes, and unread explains why the last account read failed
	account *codexappserverv1.AccountResponse
	unread  string
	// Rows as last listed
	rows []row
	// asked counts the status reads requested and heard is the number for the last accepted read, so the page drops a read that answers
	// after a later read
	asked, heard int
	// The report of the last switch of each provider onto the Codex app or off it, by the provider's name
	reports map[string][]string
}

// row is a page row: the program, a provider, the Codex account or an action on that account, the app servers, the Codex extras, an
// option or the advanced options row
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

func (p *page) openIn(hub *cards.Hub) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   PageTitle,
		Glyph:   t.Glyphs.Models,
		Key:     codexappconfig.Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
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
		Detail: func(i int) []string { return p.detail(p.rows[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(p.rows[i].setting) },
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
	var cmd tea.Cmd
	if hub == nil {
		hub, cmd = p.kit.Show(codexappconfig.Screen, p.list)
	} else {
		cmd = hub.Push(p.list)
	}
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.options.Load(nil), p.read(nil))
}

// Whether the profile signs Codex in with Codex's own sign-in, as last read
func (p *page) own() bool {
	return p.status.GetSignIn() == codexappconfig.ByCodex
}

// read reads the Codex app's status, with the program looked at, then runs then. With Codex's own sign-in its account is read too. A failed
// read of either raises its reason as a toast on the first failure after a good read and when a then waits on it.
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
				unread = lang.Reason(failure)
			}
		}
		return func() tea.Cmd {
			var failed tea.Cmd
			if at > p.heard {
				p.heard = at
				switch {
				case err != nil && (p.err == nil || then != nil):
					failed = p.hub.Fail(lang.Reason(err))
				case err == nil && unread != "" && (p.unread == "" || then != nil):
					failed = p.hub.Fail(unread)
				}
				p.err, p.loaded = err, true
				if err == nil {
					p.status, p.account, p.unread = status, account, unread
				}
				p.list.Refresh()
			}
			if then != nil {
				return tea.Batch(failed, then())
			}
			return failed
		}
	})
}

// order returns the page rows once read: the program, the providers, the Codex sign-in while the profile uses it, the app servers, the
// Codex extras, then the options and the advanced options row. It also returns the advanced options row cells when that row exists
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

// acts returns the actions for the Codex sign-in: signing in, in a browser or by a code, and signing out while signed in
func (p *page) acts() []*act {
	if p.account == nil {
		return nil
	}
	out := []*act{
		{"Sign in", "Opens the ChatGPT sign-in for Codex in a browser on this computer.", "sign in", func(*cards.List) tea.Cmd { return p.signIn(false) }},
		{"Sign in by code", "Use a code to sign in from a browser on another device.", "sign in",
			func(*cards.List) tea.Cmd { return p.signIn(true) }},
	}
	if p.account.GetSigned() {
		out = append(out, &act{"Sign out", "Signs Codex out. Sessions on the Codex app can't continue until it is signed in again.", "sign out", p.signOut})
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
			return []string{"Program", "", render.Bad("Outdated", t)}
		}
		return []string{"Program", "", "Installed"}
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
		return []string{"App servers", opens, fmt.Sprintf("%d running", len(p.status.GetLive()))}
	case r.extras:
		return []string{"Plugins and MCP servers", opens, ""}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return advanced
}

// detail returns the lines under the list about the current row, never repeating the row text or the first line
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.program:
		var problems, paths []string
		if problem := p.status.GetProblem(); problem != "" {
			problems = append(problems, render.Bad(strs.Full(problem), t))
		}
		if program := p.status.GetProgram(); program != "" {
			paths = append(paths, program)
		}
		return render.Blocks(problems, paths)
	case r.provider != nil:
		head := []string{"Handled by icebath agent."}
		if r.provider.GetOn() {
			head = []string{"Handled by Codex in this profile."}
		}
		var report []string
		for _, line := range p.reports[r.provider.GetName()] {
			report = append(report, render.Dim(line, t))
		}
		return render.Blocks(head, report)
	case r.account:
		return p.accountLines()
	case r.extras:
		return p.handoverLines()
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

// What a Codex thread of the profile is handed of its MCP servers and of Codex's plugins, as the last read says
func (p *page) handoverLines() []string {
	t := p.kit.Env.Theme
	handover := p.status.GetHandover()
	if handover == nil {
		return []string{"Codex's own plugins and MCP servers, and what a thread of the profile is handed."}
	}
	var servers, plugins, problems []string
	if handed := handover.GetHanded(); len(handed) > 0 {
		names := make([]string, len(handed))
		for i, server := range handed {
			names[i] = server.GetName()
			if codexName := server.GetCodexName(); codexName != "" && codexName != server.GetName() {
				names[i] += " as " + codexName
			}
			if dropped := server.GetDropped(); len(dropped) > 0 {
				names[i] += " (left out: " + strings.Join(dropped, ", ") + ")"
			}
		}
		servers = append(servers, "Codex runs "+strs.Count(len(names), "MCP server")+" of the profile itself: "+strs.And(names)+".")
	}
	if kept := handover.GetKept(); len(kept) > 0 {
		names := make([]string, len(kept))
		for i, server := range kept {
			names[i] = server.GetName() + " (" + server.GetReason() + ")"
		}
		servers = append(servers, "icebath keeps running "+strs.And(names)+".")
	}
	if owned := handover.GetOwned(); len(owned) > 0 {
		servers = append(servers, render.Warm("Codex's own settings name "+strs.And(owned)+", so Codex runs its own servers of those names.", t))
	}
	if len(servers) == 0 {
		servers = append(servers, "Codex is handed none of the profile's MCP servers.")
	}
	if ready := handover.GetReady(); len(ready) > 0 {
		plugins = append(plugins, "Codex plugins ready: "+strs.And(ready)+".")
	}
	if off := handover.GetOff(); len(off) > 0 {
		names := make([]string, len(off))
		for i, plugin := range off {
			names[i] = pluginID(plugin) + " (" + plugin.GetAvailability() + ")"
		}
		plugins = append(plugins, render.Dim("Left off, as Codex says they can't be used: "+strs.And(names)+".", t))
	}
	if problem := handover.GetProblem(); problem != "" {
		problems = append(problems, render.Bad(strs.Full(problem), t))
	}
	return render.Blocks(servers, plugins, problems)
}

// A plugin of Codex by the id Codex knows it by, its name at its marketplace
func pluginID(plugin *codexappserverv1.Plugin) string {
	if plugin.GetMarketplace() == "" {
		return plugin.GetName()
	}
	return plugin.GetName() + "@" + plugin.GetMarketplace()
}

// Whether Codex says the plugin can be used: an availability it does not give, as older releases do, counts as one
func usable(plugin *codexappserverv1.Plugin) bool {
	available := strings.TrimSpace(plugin.GetAvailability())
	return available == "" || strings.EqualFold(available, "AVAILABLE")
}

// accountLines describes the Codex account: who is signed in, on what plan, and how much of each limit is used
func (p *page) accountLines() []string {
	t := p.kit.Env.Theme
	switch {
	case p.account == nil:
		return []string{"Codex stores its sign-in in its own folder."}
	case !p.account.GetSigned():
		return render.Blocks([]string{"Codex is not signed in."}, []string{render.Dim("Sign in below.", t)})
	}
	var head []string
	switch kind := p.account.GetKind(); kind {
	case "":
		head = []string{"Codex needs no sign-in of its own, as the model provider its own settings name takes no OpenAI sign-in."}
	case appserver.AccountAPIKey:
		head = []string{"Signed in with an API key."}
	case appserver.AccountChatGPT:
		head = []string{strings.TrimSpace("Signed in to ChatGPT "+p.account.GetPlan()) + "."}
	case appserver.AccountBedrock:
		head = []string{"Signed in to Amazon Bedrock."}
	case appserver.AccountGoogleGCP:
		head = []string{"Signed in to Google Cloud."}
	default:
		head = []string{"Signed in with " + kind + "."}
	}
	var limits []string
	for _, limit := range p.account.GetLimits() {
		line := fmt.Sprintf("%d%% of the limit used", limit.GetUsed())
		if minutes := limit.GetMinutes(); minutes > 0 {
			line = fmt.Sprintf("%d%% of the %s limit used", limit.GetUsed(), strs.Span(time.Duration(minutes)*time.Minute))
		}
		if resets := limit.GetResets(); resets != nil {
			line += ", resets " + resets.AsTime().Local().Format("Jan 2 15:04")
		}
		limits = append(limits, render.Dim(line+".", t))
	}
	return render.Blocks(head, limits)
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
		return []wm.Hint{{Action: "hub.use", Label: "disable"}}
	case r.provider != nil:
		return []wm.Hint{{Action: "hub.use", Label: "enable"}}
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

// turn moves the provider onto the Codex app, or back onto the icebath agent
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
		// The head of the report is told at once, and the whole report stays under the provider's row
		if p.reports == nil {
			p.reports = map[string][]string{}
		}
		p.reports[provider.GetName()] = done.GetLines()
		return p.read(func() tea.Cmd { return p.hub.Done(done.GetNote()) })
	})
}

// signIn starts a Codex sign-in. It copies the sign-in link and shows the code to type there, while Codex waits for the sign-in to finish
func (p *page) signIn(device bool) tea.Cmd {
	p.hub.Busy("Starting the sign-in...")
	return tui.Call(p.hub, func() (*codexappserverv1.SignInResponse, error) {
		return p.service.SignIn(p.kit.Env.Ctx, &codexappserverv1.SignInRequest{Profile: p.profile, Device: device})
	}, func(started *codexappserverv1.SignInResponse) tea.Cmd {
		told := "Open the copied link on this computer: " + started.GetUrl() + ". After signing in, refresh this screen."
		if code := started.GetCode(); code != "" {
			told = "Open the copied link on any device: " + started.GetUrl() + " and enter the code " + code + ". After signing in, refresh this screen."
		}
		return tea.Batch(clip.Copy(started.GetUrl()), p.hub.Done(told))
	})
}

// Asks before Codex is signed out, then signs it out
func (p *page) signOut(l *cards.List) tea.Cmd {
	l.Confirm(cards.Question{Text: "Sign Codex out? Sessions on the Codex app can't continue until it is signed in again.", Verb: "Sign out"},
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

// servers lists the app servers that run for the profile sessions
func (p *page) servers() tea.Cmd {
	t := p.kit.Env.Theme
	live := p.status.GetLive()
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "App servers",
		Glyph:   t.Glyphs.Server,
		Key:     codexappconfig.Screen + ":servers",
		Context: cards.HubContext,
		Intro: func() []string {
			return []string{"The Codex app servers running for the profile's sessions, one for each session."}
		},
		Columns: []render.Column{{Title: "Session"}, {Title: "Model", Flex: 1}, {Title: "State"}},
		Rows: func() [][]string {
			rows := make([][]string, len(live))
			for i, server := range live {
				state := render.Dim("idle", t)
				if server.GetWorking() {
					state = render.Good("working", t)
				}
				rows[i] = []string{server.GetSession(), server.GetModel(), state}
			}
			return rows
		},
		Detail: func(i int) []string {
			server := live[i]
			lines := []string{fmt.Sprintf("Process %d, thread %s.", server.GetPid(), server.GetThread())}
			if window := server.GetWindow(); window > 0 {
				lines = append(lines, render.Dim(fmt.Sprintf("Its last request used %d%% of the model's window.", server.GetTokens()*100/window), t))
			}
			if compactions := server.GetCompactions(); compactions > 0 {
				lines = append(lines, render.Dim("Codex shortened the thread "+strs.Count(int(compactions), "time")+" here.", t))
			}
			if served := server.GetServed(); served != nil {
				lines = append(lines, render.Dim("Last served a request at "+served.AsTime().Local().Format("15:04")+".", t))
			}
			return lines
		},
		Empty: func() string { return "No Codex app servers are running for this profile." },
	})
	list.ToggleDetail()
	return p.hub.Push(list)
}

// Lists Codex's own plugins and MCP servers, read from Codex
func (p *page) extras() tea.Cmd {
	p.hub.Busy("Loading Codex plugins and MCP servers...")
	return tui.Call(p.hub, func() (*codexappserverv1.ExtrasResponse, error) {
		return p.service.Extras(p.kit.Env.Ctx, &codexappserverv1.ExtrasRequest{Profile: p.profile})
	}, func(extras *codexappserverv1.ExtrasResponse) tea.Cmd {
		p.hub.Quiet()
		// The problem that kept Codex from listing everything is raised once as a toast
		var problem tea.Cmd
		if said := extras.GetProblem(); said != "" {
			problem = p.hub.Fail(strs.Full(said))
		}
		t := p.kit.Env.Theme
		type entry struct{ name, kind, state, about string }
		var entries []entry
		for _, plugin := range extras.GetPlugins() {
			state := "Off"
			if plugin.GetEnabled() {
				state = render.Good("On", t)
			}
			about := "From the marketplace " + plugin.GetMarketplace() + "."
			switch available := strings.TrimSpace(plugin.GetAvailability()); {
			case !usable(plugin):
				state = render.Bad("Can't be used", t)
				about += " Codex says it is " + available + ", so sessions on the Codex app leave it off."
			case available != "":
				about += " Codex says it can be used."
			}
			entries = append(entries, entry{plugin.GetName(), "Plugin", state, about})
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
				return []string{"Set up in Codex, separate from icebath's tools."}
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
			Empty:  func() string { return "No plugins or MCP servers yet." },
		})
		list.ToggleDetail()
		return tea.Batch(p.hub.Push(list), problem)
	})
}
