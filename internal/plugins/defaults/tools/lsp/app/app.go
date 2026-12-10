// The Language servers page: whether code is checked, every server with its state, adding your own server, installing servers, stopping
// the running servers, trusting the folders they were kept out of, a page for each server, and the options for the area
package app

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen ID for Language servers
const Screen = "lsp"

// How often the page reads the server status while it is open, so the page shows a server that starts or stops
const refresh = 2 * time.Second

// Page headings: the servers by their state, then the options
const (
	runningGroup   = "Running"
	installedGroup = "Installed"
	missingGroup   = "Missing"
	offGroup       = "Off"
	optionsGroup   = "Options"
)

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := lspv1connect.NewLspServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 90,
		Title: "Language servers",
		Short: "Check the code the agent writes for errors",
		Slash: []string{"lsp"},
		Usage: "[@profile] [add|<server>]",
		Area:  lspconfig.Key,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return serverPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// The area page for one profile, and the views it opened over itself
type page struct {
	kit      *tui.Kit
	service  lspv1connect.LspServiceClient
	settings configv1connect.ConfigServiceClient
	// The profile this page shows, or the profile in use when the field is empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	status  *lspv1.StatusResponse
	loaded  bool
	err     error
	// The servers as last read in the order the page lists them, by their state and id, each by its id, and whether any of them runs
	servers []*lspv1.Server
	byID    map[string]*lspv1.Server
	running bool
	// Rows as last listed
	rows []row
	// Lists in the server pages opened over this page, read again with it
	views cards.Watched
	// The server to select once the servers are read again
	focus string
	// Whether the page reads the servers on a timer while it is shown
	watching bool
	// Server reads asked for so far, and the newest read taken, so a read that answers after a later one is dropped
	asked, heard int
}

// row is a page row: the code checking switch or another option, a server, the add server row, an action on the servers, or the
// advanced options row
type row struct {
	setting  *configv1.Setting
	server   *lspv1.Server
	add      bool
	act      *act
	advanced bool
}

// Something a row does, its name, what it does and the word on its button
type act struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

// Shows the page, then reads the servers and the options. An argument adds a server or opens a server page
func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Language servers",
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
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
		Group: func(i int) string { return p.group(p.rows[i]) },
		Words: func(i int) string { return p.words(p.rows[i]) },
		Detail: func(i int) []string {
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			if srv := p.rows[i].server; srv != nil {
				return serverFacts(srv, p.kit.Env.Theme)
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		// When the list is shown again, for example once a view over it closed, it reads the servers again and keeps following them. While
		// the page's first read runs, it only follows them
		OnFocus: func(*cards.List) tea.Cmd {
			if !p.loaded {
				return p.watch()
			}
			return tea.Batch(p.load(), p.watch())
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return p.use(l, p.rows[i]) },
			// Opens a server page, which enter also opens unless it installs the server
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if srv := p.rows[i].server; srv != nil {
					return p.page(srv.GetId())
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return p.remove(l, p.rows[i]) },
			"hub.add":    func(*cards.List, int) tea.Cmd { return p.add() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the language servers...")
				return tea.Batch(p.read(func() tea.Cmd {
					p.hub.Quiet()
					return nil
				}), p.options.Load(nil))
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	then := func() tea.Cmd {
		switch argument {
		case "":
			return nil
		case "add":
			return p.add()
		}
		if srv := p.server(argument); srv != nil {
			return p.page(srv.GetId())
		}
		return p.hub.Fail("No language server is called " + argument + ".")
	}
	return tea.Batch(cmd, p.options.Load(nil), p.read(then), p.watch())
}

// Reads the server status
func (p *page) load() tea.Cmd { return p.read(nil) }

// read reads the servers' status, then runs then. A read that answers after a later read is dropped, and then runs with the later read's
// results. A failed read raises its reason as a toast when a then waits on it and on the first failure after a good read, so the watch's
// reads do not repeat it.
func (p *page) read(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		response, err := p.service.Status(p.kit.Env.Ctx, &lspv1.StatusRequest{Profile: p.profile})
		return func() tea.Cmd {
			var failed tea.Cmd
			if at > p.heard {
				p.heard = at
				if err != nil && (p.err == nil || then != nil) {
					failed = p.hub.Fail(lang.Reason(err))
				}
				p.err, p.loaded = err, true
				if err == nil {
					p.take(response)
				}
				p.list.Refresh()
				p.views.Refresh()
			}
			if p.focus != "" {
				for i, r := range p.rows {
					if r.server != nil && r.server.GetId() == p.focus && p.list.Select(i) {
						p.focus = ""
					}
				}
			}
			if then != nil {
				return tea.Batch(failed, then())
			}
			return failed
		}
	})
}

// Reads the servers again at the refresh interval while the page is shown. It stops once the page left the screen, and a page list that
// comes back on screen starts it again, so a page the menu shows again keeps following its servers
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(), p.tick())
		}
	})
}

// Keeps the server status as read, plus the lookups the rows use: the servers by their state and id, each server by its id, and whether
// any server runs
func (p *page) take(response *lspv1.StatusResponse) {
	p.status = response
	p.servers = slices.Clone(response.GetServers())
	place := map[string]int{runningGroup: 0, installedGroup: 1, missingGroup: 2, offGroup: 3}
	slices.SortStableFunc(p.servers, func(a, b *lspv1.Server) int {
		if d := place[heading(a)] - place[heading(b)]; d != 0 {
			return d
		}
		return strings.Compare(a.GetId(), b.GetId())
	})
	p.byID = make(map[string]*lspv1.Server, len(p.servers))
	p.running = false
	for _, srv := range p.servers {
		p.byID[srv.GetId()] = srv
		p.running = p.running || srv.GetState() == lspconfig.Running
	}
}

// The server with the id as last read, or nil when no server has the id
func (p *page) server(id string) *lspv1.Server {
	return p.byID[id]
}

// order returns the page rows after the servers are read: Checks first, the servers by state and name, the add server row, the actions on
// the servers, then the options and the advanced options row. It also returns the advanced options row's cells when the page has that
// row
func (p *page) order() ([]row, []string) {
	if p.status == nil {
		return nil, nil
	}
	var rows []row
	if setting := p.options.Setting(lspconfig.Enabled); setting != nil {
		rows = append(rows, row{setting: setting})
	}
	for _, srv := range p.servers {
		rows = append(rows, row{server: srv})
	}
	rows = append(rows, row{add: true})
	for _, a := range p.acts() {
		rows = append(rows, row{act: a})
	}
	everyday, _ := p.options.Section(lspconfig.Key)
	for _, setting := range everyday {
		if setting.GetKey() != lspconfig.Enabled {
			rows = append(rows, row{setting: setting})
		}
	}
	advanced, _, ok := p.options.Advanced(lspconfig.Key)
	if ok {
		rows = append(rows, row{advanced: true})
	}
	return rows, advanced
}

// Heading a server is listed under by its state: one that failed is installed
func heading(srv *lspv1.Server) string {
	switch srv.GetState() {
	case lspconfig.Running:
		return runningGroup
	case lspconfig.Installed, lspconfig.Failed:
		return installedGroup
	case lspconfig.Off:
		return offGroup
	}
	return missingGroup
}

// The heading a row is listed under: a server under its state heading, the options under the options heading, and every other row,
// Checks included, under no heading so the rows after the servers sit with them
func (p *page) group(r row) string {
	switch {
	case r.server != nil:
		return heading(r.server)
	case r.advanced, r.setting != nil && r.setting.GetKey() != lspconfig.Enabled:
		return optionsGroup
	}
	return ""
}

// Actions on the servers: installing all of them, stopping those that run while some do, and trusting the folders some were kept out of
// while there are any
func (p *page) acts() []*act {
	out := []*act{{"Install all", "Install supported servers and show setup instructions for the rest.",
		"install", p.installAll}}
	if p.running {
		out = append(out, &act{"Stop", "Stop running servers. They restart on the next file edit.", "stop", p.stop})
	}
	if skipped := p.status.GetSkipped(); len(skipped) > 0 {
		out = append(out, &act{"Trust", "Lets servers run the project's own programs in the folders they skipped: " + strings.Join(skipped, ", ") + ".",
			"trust", p.trust})
	}
	return out
}

// Cells for a row: its name, a mark for a changed value or for a row that opens, and its value or state. The advanced options row takes
// the cells given
func (p *page) cells(r row, advanced []string) []string {
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.setting != nil:
		return p.options.Cells(r.setting)
	case r.server != nil:
		return []string{r.server.GetId(), "", stateWord(r.server, t)}
	case r.add:
		return []string{"Add", opens, ""}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	}
	return advanced
}

// The server state in one word, colored by what it means
func stateWord(srv *lspv1.Server, t theme.Theme) string {
	switch srv.GetState() {
	case lspconfig.Running:
		return render.Good(srv.GetState(), t)
	case lspconfig.Failed:
		return render.Bad(srv.GetState(), t)
	}
	return srv.GetState()
}

// Extra words a search matches for a row besides its cells: the file types a server checks, its description and the server it stands in
// for
func (p *page) words(r row) string {
	if r.server != nil {
		return strings.Join(r.server.GetExtensions(), " ") + " " + r.server.GetDescription() + " " + r.server.GetStandsInFor()
	}
	return ""
}

// Lines under the rows about the selected row: the option detail or the server status
func (p *page) detail(r row) []string {
	switch {
	case r.setting != nil:
		return p.options.Detail(r.setting)
	case r.server != nil:
		return p.about(r.server)
	}
	return nil
}

// about returns the server's concise description, its active problems, and the folders it handed to the server it stands in for, each
// block set apart.
func (p *page) about(srv *lspv1.Server) []string {
	t := p.kit.Env.Theme
	var about, notes, handed []string
	if desc := strs.Full(srv.GetDescription()); desc != "" {
		about = []string{desc}
	}
	if failed := srv.GetFailed(); len(failed) > 0 {
		notes = append(notes, render.Bad("Failed in "+strings.Join(failed, ", ")+". "+retry(srv), t))
	}
	for _, root := range srv.GetSkipped() {
		notes = append(notes, render.Warm("Blocked in untrusted folder "+root+".", t))
	}
	if by := p.offWith(srv); by != "" {
		held := "Off while " + by + " is off, as it stands in for " + by + "."
		if p.switchedOff(srv) {
			held = "Turned off. It also stays off while " + by + " is off."
		}
		notes = append(notes, render.Warm(held, t))
	}
	for _, root := range srv.GetDeclined() {
		handed = append(handed, "Hands "+root+" to "+srv.GetStandsInFor()+", which the project's settings need.")
	}
	return render.Blocks(about, notes, handed)
}

// Whether the server's own switch is off. A server that stands in for another one is also Off while that one's switch is off
func (p *page) switchedOff(srv *lspv1.Server) bool {
	return p.status != nil && slices.Contains(p.status.GetDisabled(), srv.GetId())
}

// The server this one stands in for while that server's switch is off, which keeps this one off too. Empty for any other server
func (p *page) offWith(srv *lspv1.Server) string {
	if by := srv.GetStandsInFor(); by != "" && p.status != nil && slices.Contains(p.status.GetDisabled(), by) {
		return by
	}
	return ""
}

// serverFacts returns a server's labeled values: the file types it checks, the server it stands in for, its command, where it runs from
// or how it is installed, and the folders it runs in.
func serverFacts(srv *lspv1.Server, t theme.Theme) []render.Fact {
	files := "None until it has file types"
	if len(srv.GetExtensions()) > 0 {
		files = strs.And(srv.GetExtensions())
	}
	install, running := "", ""
	if srv.GetPath() == "" && srv.GetState() != lspconfig.Off {
		install = srv.GetInstall()
	}
	if len(srv.GetRunning()) > 0 && srv.GetState() == lspconfig.Running {
		running = render.Good(strings.Join(srv.GetRunning(), ", "), t)
	}
	return []render.Fact{{Label: "Files", Value: files}, {Label: "Stands in for", Value: srv.GetStandsInFor()},
		{Label: "Command", Value: srv.GetCommand()}, {Label: "Path", Value: srv.GetPath()}, {Label: "Install", Value: install},
		{Label: "Running in", Value: running}}
}

// When a server that failed is tried again
func retry(srv *lspv1.Server) string {
	if after := srv.GetRetry(); after != "" {
		return "It is tried again after " + after + "."
	}
	return "Will retry after icebath restarts."
}

// Buttons for the selected row: what enter does, remove on a server you added or reset on a changed option, then add
func (p *page) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{add}
	}
	switch r := p.rows[i]; {
	case r.setting != nil:
		return append(p.options.Hints(r.setting), add)
	case r.server != nil:
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
		if r.server.GetInstallable() {
			hints = []wm.Hint{{Action: "hub.use", Label: "install"}, {Action: "hub.edit", Label: "open"}}
		}
		if r.server.GetAdded() {
			hints = append(hints, wm.Hint{Action: "hub.remove", Label: "remove"})
		}
		return append(hints, add)
	case r.add:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}, add}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

// What enter does on a row: changes an option, installs a missing server or opens the page for any other server, adds a server,
// runs the row action or opens the advanced options
func (p *page) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.setting != nil:
		return p.options.Change(r.setting)
	case r.server != nil && r.server.GetInstallable():
		return p.install(r.server.GetId())
	case r.server != nil:
		return p.page(r.server.GetId())
	case r.add:
		return p.add()
	case r.act != nil:
		return r.act.run(l)
	}
	_, open, _ := p.options.Advanced(lspconfig.Key)
	return open()
}

// What ctrl+d does on a row: removes a server you added after a question, or puts a changed option back to its default
func (p *page) remove(l *cards.List, r row) tea.Cmd {
	switch {
	case r.setting != nil:
		return p.options.Reset(l, r.setting)
	case r.server != nil && r.server.GetAdded():
		return p.forget(l, r.server)
	}
	return nil
}

// Asks before a server you added is removed, then removes it
func (p *page) forget(l *cards.List, srv *lspv1.Server) tea.Cmd {
	text := "Remove " + srv.GetId() + "? icebath stops using it to check " + strs.And(srv.GetExtensions()) + " files."
	if len(srv.GetExtensions()) == 0 {
		text = "Remove " + srv.GetId() + "? The program it runs stays on this computer."
	}
	l.Confirm(cards.Question{Text: text, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing " + srv.GetId() + "...")
		return tui.Call(p.hub, func() (*lspv1.RemoveResponse, error) {
			return p.service.Remove(p.kit.Env.Ctx, &lspv1.RemoveRequest{Profile: p.profile, Server: srv.GetId()})
		}, func(*lspv1.RemoveResponse) tea.Cmd {
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Removed "+srv.GetId()+"."), p.load(), p.options.Load(nil))
		})
	})
	return nil
}

// Stops the servers that run for the profile
func (p *page) stop(*cards.List) tea.Cmd {
	p.hub.Busy("Stopping the language servers...")
	return tui.Call(p.hub, func() (*lspv1.StopResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &lspv1.StopRequest{Profile: p.profile})
	}, func(r *lspv1.StopResponse) tea.Cmd {
		told := "Stopped " + strs.Count(int(r.GetStopped()), "language server") + ". The next edit starts them again."
		if r.GetStopped() == 0 {
			told = "No language server was running."
		}
		return tea.Batch(p.hub.Done(told), p.load())
	})
}

// Asks before the folders servers were kept out of are trusted, then trusts them
func (p *page) trust(l *cards.List) tea.Cmd {
	folders := strings.Join(p.status.GetSkipped(), ", ")
	l.Confirm(cards.Question{Text: "Trust " + folders + "? Language servers may then run the project's own programs there.", Verb: "Trust"},
		func() tea.Cmd {
			p.hub.Busy("Trusting the folders...")
			return tui.Call(p.hub, func() (*lspv1.TrustResponse, error) {
				return p.service.Trust(p.kit.Env.Ctx, &lspv1.TrustRequest{Profile: p.profile})
			}, func(r *lspv1.TrustResponse) tea.Cmd {
				return tea.Batch(p.hub.Done("Trusted "+strings.Join(r.GetFolders(), ", ")+". Servers run there from the next edit."), p.load())
			})
		})
	return nil
}
