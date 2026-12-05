package app

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	appkit "github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// How often the page reads how the servers stand while it is open, so a server that connects or fails shows it
const refresh = 3 * time.Second

// Headings of the page: the servers set up here and those of extensions, then the options
const (
	ownGroup       = "Yours"
	extensionGroup = "Extensions"
	optionsGroup   = "Options"
)

// The page of MCP servers on one profile: every server with its state, adding one, connecting them again, signing in to each, the page of
// each server, and the options of the area
type servers struct {
	kit      *tui.Kit
	service  mcpv1connect.McpServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	rows     []*mcpv1.Server
	// Names of the values the profile keeps
	kept   []string
	loaded bool
	failed error
	// Servers by name, the names of every value kept or read in order, and how each of those values stands, made as the servers are read
	byName map[string]*mcpv1.Server
	names  []string
	states map[string]int
	// Rows as last listed
	shown []row
	// Lists opened over the page that show servers, read again with it
	views cards.Watched
	// Server put in hand once the servers are read again
	focus string
	// The page reads the servers again while it is in view
	watching bool
	// Reads of the servers asked for so far and the newest of them taken, so a read that answers after a later one is dropped
	asked, heard int
}

// row is a page row: a server, the add server row, the all values row, an action on every server, an option or the advanced options row
type row struct {
	server   *mcpv1.Server
	add      bool
	values   bool
	act      *step
	setting  *configv1.Setting
	advanced bool
}

// Something a row does, its name, what it does and the word on its button
type step struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

func (s *servers) open(argument string) tea.Cmd {
	t := s.kit.Env.Theme
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "MCP servers",
		Glyph:   t.Glyphs.MCP,
		Key:     Screen,
		Context: cards.HubContext,
		// The keys of the page stay in force on every row, those the footer has no room for too
		Shared:  []string{serversContext},
		Primary: "hub.use",
		Pick:    true,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var advanced []string
			s.shown, advanced = s.order()
			cells := make([][]string, len(s.shown))
			for i, r := range s.shown {
				cells[i] = s.cells(r, advanced)
			}
			return cells
		},
		Group: func(i int) string { return s.group(s.shown[i]) },
		Words: func(i int) string {
			if server := s.shown[i].server; server != nil {
				return server.GetUrl() + " " + server.GetCommand() + " " + server.GetExtension()
			}
			return ""
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.shown) {
				return nil
			}
			return s.explain(s.shown[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.shown) {
				return nil
			}
			if server := s.shown[i].server; server != nil {
				return serverFacts(server, s.kit.Env.Theme)
			}
			return s.options.Facts(s.shown[i].setting)
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.failed, "") },
		// Back in view, such as once a view over it closed, the list reads the servers again and follows them from then on. While the read
		// the page opened with runs, it only follows them
		OnFocus: func(*cards.List) tea.Cmd {
			if !s.loaded {
				return s.watch()
			}
			return tea.Batch(s.load(""), s.watch())
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true, "mcp.reload": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(l *cards.List, i int) tea.Cmd { return s.use(l, s.shown[i]) },
			"mcp.toggle": s.with(func(_ *cards.List, server *mcpv1.Server) tea.Cmd { return s.toggle(server) }),
			"mcp.test":   s.with(func(_ *cards.List, server *mcpv1.Server) tea.Cmd { return s.test(server) }),
			"mcp.signin": s.with(func(_ *cards.List, server *mcpv1.Server) tea.Cmd { return s.signin(server, "") }),
			"hub.edit":   s.with(func(_ *cards.List, server *mcpv1.Server) tea.Cmd { return s.tools(server) }),
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return s.removeRow(l, s.shown[i]) },
			"hub.add":    func(*cards.List, int) tea.Cmd { return s.add() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				s.hub.Busy("Reading the servers...")
				return tea.Batch(s.read("", func() tea.Cmd {
					s.hub.Quiet()
					return nil
				}), s.options.Load(nil))
			},
			"mcp.reload": func(l *cards.List, _ int) tea.Cmd { return s.reload(l) },
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(Screen, s.list)
	s.hub = hub
	s.options = configapp.NewRows(s.kit, hub, s.settings, s.profile)
	s.options.Watch(s.list)
	argument = strings.TrimSpace(argument)
	then := func() tea.Cmd {
		switch argument {
		case "":
			return nil
		case "add":
			return s.add()
		}
		if server := s.find(argument); server != nil {
			return s.page(server.GetName())
		}
		return s.hub.Fail("Couldn't find an MCP server named " + argument + ".")
	}
	return tea.Batch(cmd, s.options.Load(nil), s.read("", then), s.watch())
}

// order returns the page rows: the servers set up here, then the extension servers, the add server row, the all values row, the actions
// on every server while the page has servers, then the options and the advanced options row. It also returns the advanced options row's
// cells when the page has that row
func (s *servers) order() ([]row, []string) {
	if !s.loaded || s.failed != nil {
		return nil, nil
	}
	var rows []row
	for _, shipped := range []bool{false, true} {
		for _, server := range s.rows {
			if (server.GetExtension() != "") == shipped {
				rows = append(rows, row{server: server})
			}
		}
	}
	rows = append(rows, row{add: true}, row{values: true})
	if len(s.rows) > 0 {
		rows = append(rows, row{act: &step{"Reconnect", "Reconnect all servers to apply changes to open sessions.", "reconnect", s.reload}})
	}
	if names := s.oauth(); len(names) > 1 {
		rows = append(rows, row{act: &step{"Sign in to all", "Sign in again to each server that supports it.",
			"sign in", func(*cards.List) tea.Cmd { return s.signinAll(names) }}})
	}
	everyday, _ := s.options.Section(mcpconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	advanced, _, ok := s.options.Advanced(mcpconfig.Key)
	if ok {
		rows = append(rows, row{advanced: true})
	}
	return rows, advanced
}

// Servers that sign in through a page of their own and are on
func (s *servers) oauth() []string {
	var names []string
	for _, server := range s.rows {
		if server.GetOauth() && server.GetEnabled() {
			names = append(names, server.GetName())
		}
	}
	return names
}

// Heading of a row: the servers under whose they are, the rows after them none, so they sit with them, and the options theirs
func (s *servers) group(r row) string {
	switch {
	case r.server != nil && r.server.GetExtension() != "":
		return extensionGroup
	case r.server != nil:
		return ownGroup
	case r.setting != nil, r.advanced:
		return optionsGroup
	}
	return ""
}

// cells returns a row's cells: a server's name and state, the add server row, an action's title, an option in the Settings layout, and
// the given cells for the advanced options row
func (s *servers) cells(r row, advanced []string) []string {
	t := s.kit.Env.Theme
	switch {
	case r.server != nil:
		return []string{r.server.GetName(), "", stateWord(r.server, t)}
	case r.add:
		return []string{"Add", render.Dim(t.Glyphs.Forward, t), ""}
	case r.values:
		return []string{"Values", render.Dim(t.Glyphs.Forward, t), render.Dim(strs.Count(len(s.kept), "value")+" kept", t)}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	case r.setting != nil:
		return s.options.Cells(r.setting)
	}
	return advanced
}

// State of a server in the words of the one function that says it, in the colour of what it means
func stateWord(server *mcpv1.Server, t theme.Theme) string {
	word := server.GetShown()
	switch word {
	case "Connected":
		return render.Good(word, t)
	case "Failed":
		return render.Bad(word, t)
	case "Needs values", "Not signed in":
		return render.Warm(word, t)
	}
	return word
}

// Lines under the list about the row in hand, never what the row or the first line says
func (s *servers) explain(r row) []string {
	switch {
	case r.server != nil:
		return s.detail(r.server)
	case r.add:
		return []string{"A catalog server, or your own server."}
	case r.values:
		return []string{"API keys and other values that your server settings read as ${NAME}."}
	case r.act != nil:
		return []string{r.act.about}
	case r.setting != nil:
		return s.options.Detail(r.setting)
	}
	return nil
}

// detail returns the line under the list about a server: what went wrong. Its facts follow.
func (s *servers) detail(server *mcpv1.Server) []string {
	if e := server.GetError(); e != "" {
		return []string{render.Bad(strs.Full(e), s.kit.Env.Theme)}
	}
	return nil
}

// serverFacts returns a server's labeled values: its address or the command that runs it, the tools it offers and those the agent can
// use, the values it lacks, its sign-in, its requests to the agent's model and to you, and the extension it comes with.
func serverFacts(server *mcpv1.Server, t theme.Theme) []render.Fact {
	// The command is quoted for a shell, so a word with a space in it shows as one word
	command, tools, allowed, missing, signed := "", "", "", "", ""
	if c := server.GetCommand(); c != "" {
		command = strs.Quote(append([]string{c}, server.GetArgs()...)...)
	}
	if n := server.GetTools(); n > 0 {
		tools = strconv.Itoa(int(n))
	}
	switch {
	case server.GetIncluded():
		allowed = "Only " + strings.Join(server.GetInclude(), ", ")
	case len(server.GetExclude()) > 0:
		allowed = "All except " + strings.Join(server.GetExclude(), ", ")
	}
	if names := server.GetMissing(); len(names) > 0 && server.GetShown() != "Needs values" {
		missing = render.Warm(strings.Join(names, ", "), t)
	}
	if server.GetOauth() && server.GetSignedIn() {
		signed = "Signed in"
	}
	asked := func(counts map[string]int32) string {
		var parts []string
		for _, key := range slices.Sorted(maps.Keys(counts)) {
			parts = append(parts, fmt.Sprintf("%s %d", strings.ReplaceAll(key, "_", " "), counts[key]))
		}
		return strings.Join(parts, ", ")
	}
	return []render.Fact{{Label: "Address", Value: server.GetUrl()}, {Label: "Command", Value: command}, {Label: "Tools", Value: tools},
		{Label: "Agent can use", Value: allowed}, {Label: "Missing values", Value: missing}, {Label: "Sign-in", Value: signed},
		{Label: "Asked the model", Value: asked(server.GetSampling())}, {Label: "Asked you", Value: asked(server.GetElicitation())},
		{Label: "Extension", Value: server.GetExtension()}}
}

// Buttons for the row in hand: on a server open, turn off or on, test, remove for one of yours, and add. What a row does on any other
func (s *servers) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "add"}
	if i < 0 || i >= len(s.shown) {
		return []wm.Hint{add}
	}
	switch r := s.shown[i]; {
	case r.server != nil:
		toggle := "enable"
		if r.server.GetEnabled() {
			toggle = "disable"
		}
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "mcp.toggle", Label: toggle}, {Action: "mcp.test", Label: "test"}}
		if r.server.GetExtension() == "" {
			hints = append(hints, wm.Hint{Action: "hub.remove", Label: "remove"})
		}
		return append(hints, add)
	case r.add:
		return []wm.Hint{{Action: "hub.use", Label: "add"}}
	case r.values:
		return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}, add}
	case r.setting != nil:
		return append(s.options.Hints(r.setting), add)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

// use runs enter on a row: it opens a server's page, adds a server, opens all values, runs the row's action, changes an option or opens
// the advanced options
func (s *servers) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.server != nil:
		return s.page(r.server.GetName())
	case r.add:
		return s.add()
	case r.values:
		return s.allValues()
	case r.act != nil:
		return r.act.run(l)
	case r.setting != nil:
		return s.options.Change(r.setting)
	}
	_, open, _ := s.options.Advanced(mcpconfig.Key)
	return open()
}

// What ctrl+d does on a row: removes a server of yours after a question, or puts a changed option back to its default
func (s *servers) removeRow(l *cards.List, r row) tea.Cmd {
	switch {
	case r.server != nil:
		return s.remove(l, r.server)
	case r.setting != nil:
		return s.options.Reset(l, r.setting)
	}
	return nil
}

// Action on the server of the row in hand, nothing on any other row
func (s *servers) with(act func(l *cards.List, server *mcpv1.Server) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(l *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(s.shown) || s.shown[i].server == nil {
			return nil
		}
		return act(l, s.shown[i].server)
	}
}

// Reads the servers again, the named one put in hand
func (s *servers) load(focus string) tea.Cmd { return s.read(focus, nil) }

// read reads the servers again, puts the named one under the cursor, then runs then. A read that answers after a later read is dropped,
// and then runs with the later read's results. A failed read raises its reason as a toast when a then waits on it and on the first
// failure after a good read, so the watch's reads do not repeat it.
func (s *servers) read(focus string, then func() tea.Cmd) tea.Cmd {
	if focus != "" {
		s.focus = focus
	}
	s.asked++
	at := s.asked
	return tui.AsyncTo(s.hub, func() func() tea.Cmd {
		response, err := s.service.List(s.kit.Env.Ctx, &mcpv1.ListRequest{Profile: s.profile})
		return func() tea.Cmd {
			var failed tea.Cmd
			if at > s.heard {
				s.heard = at
				if err != nil && (s.failed == nil || then != nil) {
					failed = s.hub.Fail(tui.Reason(err))
				}
				s.loaded, s.failed = true, err
				if err == nil {
					s.take(response)
				}
				s.list.Refresh()
				s.views.Refresh()
			}
			if s.focus != "" {
				for i, r := range s.shown {
					if r.server != nil && r.server.GetName() == s.focus && s.list.Select(i) {
						s.focus = ""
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

// Reads the servers again every little while, while the page is in view. It stops once the page left the screen, and a list of the page
// that comes back into view starts it again, so a page the menu shows again goes on following its servers
func (s *servers) watch() tea.Cmd {
	if s.watching {
		return nil
	}
	s.watching = true
	return s.tick()
}

func (s *servers) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !s.hub.Shown():
				s.watching = false
				return nil
			case s.hub.Waiting():
				return s.tick()
			}
			return tea.Batch(s.load(""), s.tick())
		}
	})
}

// Keeps the servers as read in the order of their names, with what the rows and the lists of values look up in them: each server by its
// name, and every value kept or read with how it stands
func (s *servers) take(response *mcpv1.ListResponse) {
	s.rows, s.kept = response.GetServers(), response.GetKept()
	slices.SortStableFunc(s.rows, func(a, b *mcpv1.Server) int {
		return strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName()))
	})
	s.byName = make(map[string]*mcpv1.Server, len(s.rows))
	names := slices.Clone(s.kept)
	for _, server := range s.rows {
		s.byName[server.GetName()] = server
		names = append(names, server.GetValues()...)
	}
	slices.Sort(names)
	s.names = slices.Compact(names)
	s.states = make(map[string]int, len(s.names))
	for _, value := range s.names {
		s.states[value] = s.standing(value)
	}
}

// Server of the name as last read, nil for none
func (s *servers) find(name string) *mcpv1.Server {
	return s.byName[name]
}

// Turns a server on or off for new sessions
func (s *servers) toggle(server *mcpv1.Server) tea.Cmd {
	enabled := !server.GetEnabled()
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*mcpv1.EnableResponse, error) {
		return s.service.Enable(s.kit.Env.Ctx, &mcpv1.EnableRequest{Profile: s.profile, Name: server.GetName(), Enabled: enabled})
	}, func(*mcpv1.EnableResponse) tea.Cmd {
		told := server.GetName() + " is now off for new sessions."
		if enabled {
			told = server.GetName() + " is now on for new sessions."
		}
		return tea.Batch(s.hub.Done(told), s.load(""), s.options.Load(nil))
	})
}

// Connects to a server once and counts its tools
func (s *servers) test(server *mcpv1.Server) tea.Cmd {
	s.hub.Busy("Connecting to " + server.GetName() + "...")
	return tui.Call(s.hub, func() (*mcpv1.ProbeResponse, error) {
		return s.service.Probe(s.kit.Env.Ctx, &mcpv1.ProbeRequest{Profile: s.profile, Name: server.GetName()})
	}, func(r *mcpv1.ProbeResponse) tea.Cmd {
		if !r.GetOk() {
			failed := "Couldn't connect to " + server.GetName() + "."
			// A server that answered the handshake connected, and failed after it, such as while it listed its tools
			if r.GetInitialized() {
				failed = server.GetName() + " connected, then failed."
			}
			return s.hub.Fail(strings.TrimSpace(failed + " " + strs.Full(r.GetError()) + " " + strs.Full(r.GetNextStep())))
		}
		return s.hub.Done(server.GetName() + " connected and offers " + strs.Count(len(r.GetTools()), "tool") + ".")
	})
}

// Asks before a server of yours is removed with its sign-in and the files it downloaded, then removes it
func (s *servers) remove(l *cards.List, server *mcpv1.Server) tea.Cmd {
	if extension := server.GetExtension(); extension != "" {
		return s.hub.Fail(server.GetName() + " comes with the extension " + extension + ", so it can't be removed. Turn it off instead.")
	}
	l.Confirm(cards.Question{Text: "Remove " + server.GetName() + "? Its sign-in and any files it downloaded are deleted too.", Verb: "Remove",
		Deletes: true}, func() tea.Cmd {
		s.hub.Busy("Removing " + server.GetName() + "...")
		return tui.Call(s.hub, func() (*mcpv1.RemoveResponse, error) {
			return s.service.Remove(s.kit.Env.Ctx, &mcpv1.RemoveRequest{Profile: s.profile, Name: server.GetName(), Purge: true})
		}, func(*mcpv1.RemoveResponse) tea.Cmd {
			return tea.Batch(s.hub.PopTo(s.list), s.hub.Done("Removed "+server.GetName()+"."), s.load(""), s.options.Load(nil))
		})
	})
	return nil
}

// Connects every server of the profile again, so open sessions get what changed, asking first while Confirm is on: the rule /reload-mcp
// follows too
func (s *servers) reload(l *cards.List) tea.Cmd {
	run := func() tea.Cmd {
		s.hub.Busy("Connecting the servers again...")
		return tui.Call(s.hub, func() (*mcpv1.ReloadResponse, error) {
			return s.service.Reload(s.kit.Env.Ctx, &mcpv1.ReloadRequest{Profile: s.profile})
		}, func(r *mcpv1.ReloadResponse) tea.Cmd {
			told := "Connected " + strs.Count(int(r.GetServers()), "server") + " again, with " + strs.Count(int(r.GetTools()), "tool") + "."
			if r.GetServers() == 0 {
				told = "No server is connected now."
			}
			// Which servers came back, came new and went, as /reload-mcp says them
			for _, change := range []struct {
				label string
				names []string
			}{{"Connected again", r.GetReconnected()}, {"Added", r.GetAdded()}, {"Removed", r.GetRemoved()}} {
				if len(change.names) > 0 {
					told += " " + change.label + ": " + strings.Join(change.names, ", ") + "."
				}
			}
			if failed := r.GetFailed(); len(failed) > 0 {
				return tea.Batch(s.load(""), s.hub.Fail(told+" Couldn't connect "+strings.Join(failed, ", ")+"."))
			}
			return tea.Batch(s.load(""), s.hub.Done(told))
		})
	}
	ask := func() tea.Cmd {
		l.Confirm(cards.Question{Verb: "Reconnect", Text: "Reconnect all MCP servers to apply your changes to open sessions? " +
			"Each session will resend its full history with the next message, which costs more."}, run)
		return nil
	}
	confirm := s.options.Setting(mcpconfig.ReloadConfirm)
	switch {
	case confirm == nil:
		return ask()
	case appkit.Shown(confirm.GetValue()):
		// Confirm written as a reference is read for use, off the loop of the screen, before it decides
		return tui.Call(s.hub, func() (string, error) {
			return appkit.Used(s.kit.Env.Ctx, s.settings, mcpconfig.ReloadConfirm, s.profile)
		}, func(used string) tea.Cmd {
			if !appkit.On(used) {
				return run()
			}
			return ask()
		})
	case confirm.GetValue() == "false":
		return run()
	}
	return ask()
}

// Signs in to a server, in the browser of this computer or with a code on another device
func (s *servers) signin(server *mcpv1.Server, flow string) tea.Cmd {
	return signin(s.kit, s.hub, s.service, &mcpv1.LoginRequest{Profile: s.profile, Name: server.GetName(), Flow: flow}, "", func(event *mcpv1.LoginEvent) tea.Cmd {
		return tea.Batch(s.signedIn(server.GetName(), event), s.load(""))
	})
}

// Signs in to each server in turn, the next once the last one ended
func (s *servers) signinAll(names []string) tea.Cmd {
	if len(names) == 0 {
		return nil
	}
	return signin(s.kit, s.hub, s.service, &mcpv1.LoginRequest{Profile: s.profile, Name: names[0]}, "", func(event *mcpv1.LoginEvent) tea.Cmd {
		note := s.signedIn(names[0], event)
		if len(names) == 1 {
			return tea.Batch(note, s.load(""))
		}
		return tea.Batch(note, s.signinAll(names[1:]))
	})
}

// Note of how a sign in ended
func (s *servers) signedIn(name string, event *mcpv1.LoginEvent) tea.Cmd {
	switch {
	case event.GetError() != "":
		return s.hub.Fail("Couldn't sign in to " + name + ". " + strs.Full(event.GetError()))
	case event.GetNoToken():
		return s.hub.Fail("The sign-in to " + name + " did not complete. Try again.")
	}
	return s.hub.Done("Signed in to " + name + ". It offers " + strs.Count(int(event.GetTools()), "tool") + ".")
}

// Reasons as sentences, one after another
func sentences(reasons []string) string {
	out := make([]string, len(reasons))
	for i, reason := range reasons {
		out[i] = strs.Full(reason)
	}
	return strings.Join(out, " ")
}
