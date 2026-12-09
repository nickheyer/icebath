package app

import (
	"encoding/json"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// byCommand, byAddress and bySignin are the choice IDs for the ways a server connects
const (
	byCommand = "command"
	byAddress = "address"
	bySignin  = "signin"
)

// The ways a server connects as a list to pick from
var ways = []tui.Choice{
	{ID: byCommand, Title: "Local command", Detail: "Local command using standard input and output"},
	{ID: byAddress, Title: "Web address", Detail: "Remote server URL"},
	{ID: bySignin, Title: "Address with sign-in", Detail: "Remote server with browser sign-in"},
}

// How a server connects
func way(server *mcpv1.Server) string {
	switch {
	case server.GetUrl() == "":
		return byCommand
	case server.GetOauth():
		return bySignin
	}
	return byAddress
}

// Title of a way a server connects
func wayTitle(id string) string {
	for _, choice := range ways {
		if choice.ID == id {
			return choice.Title
		}
	}
	return ""
}

// entry is a row on a server page: an action on the server, a row that opens its own view, the connection way, or one server option
type entry struct {
	act      *step
	tools    bool
	values   bool
	connects bool
	advanced bool
	setting  *configv1.Setting
}

// sectionOf returns the settings section key for the named server
func sectionOf(name string) string { return mcpconfig.Servers + "." + name }

// page opens the server page. The trailer shows the server state, and the rows turn the server off or on, sign in, run a test, open its tools
// and values, change how it connects, edit its everyday settings such as the connection fields, trust and starting on first use, open its
// advanced options and remove the server
func (s *servers) page(name string) tea.Cmd {
	t := s.kit.Env.Theme
	var lines []entry
	var view *cards.List
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   plain(name),
		Glyph:   t.Glyphs.MCP,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Shared:  []string{serversContext},
		Primary: "hub.use",
		Free:    map[string]bool{"mcp.reload": true},
		// The frame's trailer shows the server's status, so a change to it does not move any row.
		// The server's extension never changes while the page is open.
		Status: func() string {
			if server := s.find(name); server != nil {
				return state(server)
			}
			return ""
		},
		IntroFacts: func() []render.Fact {
			if server := s.find(name); server != nil {
				return []render.Fact{{Label: "Extension", Value: plain(server.GetExtension())}}
			}
			return nil
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			lines = s.lines(name)
			cells := make([][]string, len(lines))
			for i, e := range lines {
				cells[i] = s.entryCells(name, e)
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return s.entryDetail(lines[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return s.options.Facts(lines[i].setting)
		},
		Empty: func() string { return "There is no MCP server " + plain(name) + " now." },
		// When the page is focused again, it reads its server again and keeps watching it
		OnFocus: func(*cards.List) tea.Cmd { return tea.Batch(s.load(""), s.watch()) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			switch e := lines[i]; {
			case e.setting != nil:
				return s.options.Hints(e.setting)
			case e.act != nil:
				return []wm.Hint{{Action: "hub.use", Label: e.act.verb}}
			case e.connects:
				return []wm.Hint{{Action: "hub.use", Label: "change"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return s.useEntry(l, name, lines[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if lines[i].setting != nil {
					return s.options.Reset(l, lines[i].setting)
				}
				return nil
			},
			"mcp.reload": func(l *cards.List, _ int) tea.Cmd { return s.reload(l) },
		},
	})
	view.ToggleDetail()
	s.options.Watch(view)
	s.views.Add(view)
	return s.hub.Push(view)
}

// state returns a server page's trailer: the server's state in words.
func state(server *mcpv1.Server) string {
	switch server.GetShown() {
	case "Connected":
		if n := server.GetTools(); n > 0 {
			return "Connected, with " + strs.Count(int(n), "tool")
		}
		return "Connected"
	case "Not connected":
		return "Not connected yet, connects when a session needs its tools"
	case "Failed":
		return "Couldn't connect"
	case "Off":
		return "Disabled for new sessions"
	case "Needs values":
		return "Needs values that are not set: " + strings.Join(plainAll(server.GetMissing()), ", ")
	case "Starts on first use":
		return "Starts the first time the agent uses one of its tools"
	case "Resting until used":
		return "Idle, starts when the agent needs a tool"
	}
	return plain(server.GetShown())
}

// lines returns the current rows for a server page, or nil when the server is gone
func (s *servers) lines(name string) []entry {
	server := s.find(name)
	if server == nil {
		return nil
	}
	toggle := &step{"Disable", "New sessions stop loading it.", "disable", func(*cards.List) tea.Cmd { return s.toggle(server) }}
	if !server.GetEnabled() {
		toggle = &step{"Enable", "New sessions load it.", "enable", func(*cards.List) tea.Cmd { return s.toggle(server) }}
	}
	out := []entry{{act: toggle}}
	if server.GetOauth() {
		signin := &step{"Sign in", "Signs in with the browser on this computer.", "sign in", func(*cards.List) tea.Cmd { return s.signin(server, "") }}
		if server.GetSignedIn() {
			signin.title = "Reconnect"
		}
		out = append(out, entry{act: signin}, entry{act: &step{"Sign in with a code", "Signs in on another device with a code, for a computer " +
			"without a browser.", "sign in", func(*cards.List) tea.Cmd { return s.signin(server, "device") }}})
	}
	out = append(out, entry{act: &step{"Test", "Connect once and count available tools.", "test", func(*cards.List) tea.Cmd { return s.test(server) }}},
		entry{tools: true})
	if len(server.GetValues()) > 0 {
		out = append(out, entry{values: true})
	}
	out = append(out, entry{connects: true})
	everyday, _ := s.options.Section(sectionOf(name))
	for _, setting := range everyday {
		out = append(out, entry{setting: setting})
	}
	out = append(out, entry{advanced: true})
	if server.GetExtension() == "" {
		out = append(out, entry{act: &step{"Remove", "Remove the server with its sign-in and downloaded files.", "remove",
			func(l *cards.List) tea.Cmd { return s.remove(l, server) }}})
	}
	return out
}

// entryCells returns the cells for one row on a server page
func (s *servers) entryCells(name string, e entry) []string {
	t := s.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	server := s.find(name)
	switch {
	case e.setting != nil:
		return s.options.Cells(e.setting)
	case e.act != nil:
		return []string{e.act.title, "", ""}
	case e.tools:
		return []string{"Tools", opens, render.Dim(toolsWords(server), t)}
	case e.values:
		return []string{"Values", opens, render.Dim(valuesWords(server), t)}
	case e.connects:
		return []string{"Connection", "", wayTitle(way(server))}
	}
	return []string{"Advanced", opens, render.Dim(s.advancedWords(server), t)}
}

// toolsWords sums up in a few words which server tools the agent may use
func toolsWords(server *mcpv1.Server) string {
	switch {
	case server.GetIncluded():
		return "Only " + strs.Count(len(server.GetInclude()), "tool")
	case len(server.GetExclude()) > 0:
		return "All but " + strs.Count(len(server.GetExclude()), "tool")
	}
	return "All"
}

// The values a server reads, in a few words
func valuesWords(server *mcpv1.Server) string {
	said := strs.Count(len(server.GetValues()), "value")
	if missing := len(server.GetMissing()); missing > 0 {
		said += ", " + strconv.Itoa(missing) + " not set"
	}
	return said
}

// advancedWords sums up the advanced row for a server in a few words: the number of settings, and how many changed
func (s *servers) advancedWords(server *mcpv1.Server) string {
	settings := s.advancedSettings(server)
	changed := 0
	for _, setting := range settings {
		if setting.GetSource() == configv1.Source_SOURCE_FILE {
			changed++
		}
	}
	said := strs.Count(len(settings), "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// advancedSettings returns every setting behind the advanced row for a server: the advanced server settings, then every setting in each
// field group
func (s *servers) advancedSettings(server *mcpv1.Server) []*configv1.Setting {
	_, rare := s.options.Section(sectionOf(server.GetName()))
	for _, part := range mcpconfig.Parts(server.GetUrl() != "") {
		everyday, advanced := s.options.Section(sectionOf(server.GetName()) + "." + part.Key)
		rare = append(append(rare, everyday...), advanced...)
	}
	return rare
}

// entryDetail returns the detail lines under a server page for the current row
func (s *servers) entryDetail(e entry) []string {
	switch {
	case e.setting != nil:
		return s.options.Detail(e.setting)
	case e.act != nil:
		return []string{e.act.about}
	case e.tools:
		return []string{"Tools available to new sessions."}
	case e.values:
		return []string{"API keys and other values its settings read as ${NAME}."}
	case e.connects:
		return []string{"Local command or remote URL, with optional sign-in."}
	}
	return []string{"Timeouts, costs and permissions for model requests and user input."}
}

// useEntry runs the Enter action for a row on a server page
func (s *servers) useEntry(l *cards.List, name string, e entry) tea.Cmd {
	server := s.find(name)
	if server == nil {
		return nil
	}
	switch {
	case e.setting != nil:
		return s.options.Change(e.setting)
	case e.act != nil:
		return e.act.run(l)
	case e.tools:
		return s.tools(server)
	case e.values:
		return s.values(server)
	case e.connects:
		return s.kit.Pick(s.hub, "Connection", "choose", ways, way(server), func(choice tui.Choice) tea.Cmd {
			return s.reconnect(server, choice.ID)
		})
	}
	return s.advanced(server)
}

// settingsOf returns the server settings from the server listing, with secrets masked, so the page can change and save them
func settingsOf(server *mcpv1.Server) map[string]any {
	settings := map[string]any{}
	json.Unmarshal([]byte(server.GetSettings()), &settings)
	return settings
}

// Changes how a server connects: between an address and one with sign-in at once, to another way after asking what that way needs
func (s *servers) reconnect(server *mcpv1.Server, to string) tea.Cmd {
	from, name := way(server), server.GetName()
	settings := settingsOf(server)
	switch {
	case to == from:
		return nil
	case to != byCommand && from != byCommand:
		if to == bySignin {
			settings["auth"] = "oauth"
			return s.keep(name, settings, name+" now asks you to sign in.", nil)
		}
		delete(settings, mcpconfig.Auth)
		delete(settings, mcpconfig.OAuth)
		return s.keep(name, settings, name+" is now reached with no sign-in.", nil)
	}
	f := s.kit.Flow(s.hub, "Connection")
	if to == byCommand {
		return f.Ask("Enter the command that starts the server.", commandFields(), "Save", func(values map[string]string) tea.Cmd {
			for _, field := range mcpconfig.Only(true) {
				delete(settings, field)
			}
			settings["command"] = strings.TrimSpace(values["command"])
			if args := strings.TrimSpace(values["args"]); args != "" {
				settings["args"] = args
			}
			return s.keep(name, settings, name+" now runs on this computer.", f)
		})
	}
	return f.Ask("", []cards.Field{addressField()}, "Save", func(values map[string]string) tea.Cmd {
		for _, field := range mcpconfig.Only(false) {
			delete(settings, field)
		}
		settings["url"] = strings.TrimSpace(values["url"])
		told := name + " is now reached at " + strings.TrimSpace(values["url"]) + "."
		if to == bySignin {
			settings["auth"] = "oauth"
			told = name + " is now reached at " + strings.TrimSpace(values["url"]) + ", and asks you to sign in."
		}
		return s.keep(name, settings, told, f)
	})
}

// Fields that say what runs a server on this computer: its command and the words after it
func commandFields() []cards.Field {
	return []cards.Field{
		{ID: "command", Label: "Command", Help: "The program that starts the server.", Check: func(typed string) string {
			if strings.TrimSpace(typed) == "" {
				return "required"
			}
			return ""
		}},
		{ID: "args", Label: "Arguments", Help: "Command arguments using shell quoting.",
			Check: func(typed string) string {
				if _, err := strs.Shell(typed); err != nil {
					return err.Error()
				}
				return ""
			}},
	}
}

// addressField returns the form field for the server address
func addressField() cards.Field {
	return cards.Field{ID: "url", Label: "Address", Check: func(typed string) string {
		typed = strings.ToLower(strings.TrimSpace(typed))
		if !strings.HasPrefix(typed, "https://") && !strings.HasPrefix(typed, "http://") {
			return "http:// or https://"
		}
		return ""
	}}
}

// keep saves the server settings from the page, the listed values with the user changes, through the one function that checks the server
// name and the settings shape. That function writes only the changed parts and keeps a secret unchanged when its value is still the mask.
// The flow that asked for the change ends once the save succeeds
func (s *servers) keep(name string, settings map[string]any, told string, f *tui.Flow) tea.Cmd {
	data, err := json.Marshal(settings)
	if err != nil {
		return s.hub.Fail(err.Error())
	}
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*mcpv1.SaveResponse, error) {
		return s.service.Save(s.kit.Env.Ctx, &mcpv1.SaveRequest{Profile: s.profile, Name: name, Settings: string(data)})
	}, func(saved *mcpv1.SaveResponse) tea.Cmd {
		if issues := saved.GetIssues(); len(issues) > 0 {
			return s.hub.Fail(name + " was not saved. " + sentences(issues))
		}
		cmds := []tea.Cmd{s.hub.Done(told), s.load(""), s.options.Load(nil)}
		if f != nil {
			cmds = append(cmds, f.End())
		}
		return tea.Batch(cmds...)
	})
}

// advanced opens the advanced server options: the advanced server settings, then a row for each field group that opens a page with the
// fields in that group
func (s *servers) advanced(server *mcpv1.Server) tea.Cmd {
	name := server.GetName()
	parts := mcpconfig.Parts(server.GetUrl() != "")
	rare := func() []*configv1.Setting {
		_, advanced := s.options.Section(sectionOf(name))
		return advanced
	}
	return s.optionList("Advanced", Screen+":"+name+":advanced", "Advanced "+plain(name)+" settings.", rare, parts, sectionOf(name))
}

// optionList pushes a list of option rows over the hub and draws, explains and changes each option like Settings does. After the options,
// it adds a row for each field group, and that row opens a list with the fields in the group
func (s *servers) optionList(title, key, about string, settings func() []*configv1.Setting, parts []mcpconfig.Part, prefix string) tea.Cmd {
	t := s.kit.Env.Theme
	// A row is an option, or the group of fields at that place past the options
	var shown []*configv1.Setting
	var view *cards.List
	part := func(i int) (mcpconfig.Part, bool) {
		if i < len(shown) || i-len(shown) >= len(parts) {
			return mcpconfig.Part{}, false
		}
		return parts[i-len(shown)], true
	}
	view = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Settings,
		Key:     key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{about} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = settings()
			cells := make([][]string, 0, len(shown)+len(parts))
			for _, setting := range shown {
				cells = append(cells, s.options.Cells(setting))
			}
			for _, p := range parts {
				everyday, advanced := s.options.Section(prefix + "." + p.Key)
				cells = append(cells, []string{p.Title, render.Dim(t.Glyphs.Forward, t), render.Dim(strs.Count(len(everyday)+len(advanced), "setting"), t)})
			}
			return cells
		},
		Detail: func(i int) []string {
			if p, ok := part(i); ok {
				return []string{strs.Full(p.About)}
			}
			if i < 0 || i >= len(shown) {
				return nil
			}
			return s.options.Detail(shown[i])
		},
		Facts: func(i int) []render.Fact {
			if _, ok := part(i); ok || i < 0 || i >= len(shown) {
				return nil
			}
			return s.options.Facts(shown[i])
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if _, ok := part(i); ok {
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			if i < 0 || i >= len(shown) {
				return nil
			}
			return s.options.Hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if p, ok := part(i); ok {
					group := prefix + "." + p.Key
					fields := func() []*configv1.Setting {
						everyday, advanced := s.options.Section(group)
						return append(everyday, advanced...)
					}
					return s.optionList(p.Title, key+":"+p.Key, strs.Full(p.About), fields, nil, group)
				}
				return s.options.Change(shown[i])
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) {
					return nil
				}
				return s.options.Reset(l, shown[i])
			},
		},
	})
	view.ToggleDetail()
	s.options.Watch(view)
	return s.hub.Push(view)
}
