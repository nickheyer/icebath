package app

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Value states: stored in the profile, supplied only by the environment, or not set
const (
	valueKept = iota
	valueEnvironment
	valueUnset
)

// Lists the values that a server's settings read as ${NAME}, set or not. Enter sets or changes a value, and ctrl+d removes a value.
// Values are hidden, so each row shows only whether its value is set
func (s *servers) values(server *mcpv1.Server) tea.Cmd {
	name := server.GetName()
	return s.valueList("Values", Screen+":"+name+":values", "Values and keys that "+name+"'s settings read as ${NAME}.",
		"No values yet.", false, func() []string { return s.find(name).GetValues() })
}

// Every value in the profile: the values it stores, whether or not a server reads them, plus every value its servers read. A stored value
// that no server reads any more can still be removed, and a value can be set before any server reads it
func (s *servers) allValues() tea.Cmd {
	// The key cannot clash with a server values page key, since no server name is empty
	return s.valueList("Values", Screen+"::values", "Values and keys that your server settings read as ${NAME}.",
		"No values yet.", true, func() []string { return s.names })
}

// State of the value as last read, or not set when the profile does not store it and no server reads it
func (s *servers) valueState(value string) int {
	if state, ok := s.states[value]; ok {
		return state
	}
	return valueUnset
}

// Works out the state of the value from the last read: stored when the profile stores it, otherwise from the environment when every
// server that reads it finds it, otherwise not set
func (s *servers) standing(value string) int {
	if slices.Contains(s.kept, value) {
		return valueKept
	}
	read := false
	for _, server := range s.rows {
		if slices.Contains(server.GetValues(), value) {
			read = true
			if slices.Contains(server.GetMissing(), value) {
				return valueUnset
			}
		}
	}
	if read {
		return valueEnvironment
	}
	return valueUnset
}

// Pushes a list of values to set, change and remove, where each row shows the value state. When add is true, a key also sets a value
// under a new name
func (s *servers) valueList(title, key, about, empty string, add bool, names func() []string) tea.Cmd {
	t := s.kit.Env.Theme
	var shown []string
	hints := func(i int) []wm.Hint {
		var out []wm.Hint
		if i >= 0 && i < len(shown) {
			switch s.valueState(shown[i]) {
			case valueKept:
				out = []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "remove"}}
			default:
				out = []wm.Hint{{Action: "hub.use", Label: "set"}}
			}
		}
		if add {
			out = append(out, wm.Hint{Action: "hub.add", Label: "add"})
		}
		return out
	}
	actions := map[string]func(*cards.List, int) tea.Cmd{
		"hub.use": func(_ *cards.List, i int) tea.Cmd {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return s.askValue(shown[i])
		},
		"hub.remove": func(l *cards.List, i int) tea.Cmd {
			if i < 0 || i >= len(shown) || s.valueState(shown[i]) != valueKept {
				return nil
			}
			variable := shown[i]
			l.Confirm(cards.Question{Text: "Remove the value of " + plain(variable) + "? Servers using this value will fail to connect until it is restored.",
				Verb: "Remove", Deletes: true}, func() tea.Cmd { return s.setValue(variable, "") })
			return nil
		},
	}
	var free map[string]bool
	if add {
		actions["hub.add"] = func(*cards.List, int) tea.Cmd { return s.newValue() }
		free = map[string]bool{"hub.add": true}
	}
	view := cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.MCP,
		Key:     key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{about} },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			shown = names()
			rows := make([][]string, len(shown))
			for i, value := range shown {
				// A missing value has the warning mark and no words. A kept value shows dots, the same as every secret.
				mark, state := render.Warm(t.Glyphs.Warn, t), ""
				switch s.valueState(value) {
				case valueKept:
					mark, state = "", "••••••••"
				case valueEnvironment:
					mark, state = "", render.Dim("env", t)
				}
				rows[i] = []string{plain(value), mark, state}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return []string{"The text put in place of ${" + plain(shown[i]) + "}. Hidden after saving. An environment variable " +
				"with the same name overrides it."}
		},
		Empty:   func() string { return empty },
		Free:    free,
		Hints:   func(_ *cards.List, i int) []wm.Hint { return hints(i) },
		Actions: actions,
	})
	s.views.Add(view)
	return s.hub.Push(view)
}

// Asks the name of a new value, then its text
func (s *servers) newValue() tea.Cmd {
	field := cards.Field{Label: "Name", Help: "Reference this value in settings as ${NAME}.", Check: func(typed string) string {
		if !valueName.MatchString(strings.TrimSpace(typed)) {
			return "letters, digits and underscores"
		}
		return ""
	}}
	return s.kit.Ask(s.hub, "Add", field, "Next", func(text string) tea.Cmd { return s.askValue(strings.TrimSpace(text)) })
}

// Allowed value names: the same as variable names
var valueName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Asks for the value of a name in a hidden field
func (s *servers) askValue(variable string) tea.Cmd {
	field := cards.Field{Label: variable, Kind: cards.FieldSecret, Help: "The text put in place of ${" + variable + "} in the settings."}
	return s.kit.Ask(s.hub, variable, field, "Save", func(text string) tea.Cmd { return s.setValue(variable, text) })
}

// Sets a value that server settings read, or removes it when empty, through the one call that stores values
func (s *servers) setValue(variable, value string) tea.Cmd {
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*mcpv1.SetValueResponse, error) {
		return s.service.SetValue(s.kit.Env.Ctx, &mcpv1.SetValueRequest{Profile: s.profile, Name: variable, Value: value})
	}, func(*mcpv1.SetValueResponse) tea.Cmd {
		told := "Set " + variable + "."
		if value == "" {
			told = "Removed the value of " + variable + "."
		}
		return tea.Batch(s.hub.Done(told), s.load(""))
	})
}

// Opens a tick list for a server's tools: it asks the server for its tools, then turns each tool, or all tools the list shows, on or off
// for new sessions
func (s *servers) tools(server *mcpv1.Server) tea.Cmd {
	s.hub.Busy("Asking " + plain(server.GetName()) + " for its tools...")
	return tui.Call(s.hub, func() (*mcpv1.ProbeResponse, error) {
		return s.service.Probe(s.kit.Env.Ctx, &mcpv1.ProbeRequest{Profile: s.profile, Name: server.GetName()})
	}, func(r *mcpv1.ProbeResponse) tea.Cmd {
		if !r.GetOk() {
			return s.hub.Fail(strings.TrimSpace("Couldn't list " + server.GetName() + "'s tools. " + strs.Full(r.GetError()) + " " + strs.Full(r.GetNextStep())))
		}
		s.hub.Quiet()
		found := r.GetTools()
		on := make([]bool, len(found))
		for i, tool := range found {
			on[i] = allowed(server, tool.GetName())
		}
		t := s.kit.Env.Theme
		var list *cards.List
		// Rows as last built and the theme used to build them. The same rows are returned until a tick or the theme changes, so a server with
		// many tools costs nothing while nothing changes. Changing a tick drops them
		var rows [][]string
		var look theme.ID
		// The ticks the server last stored, whether a save is running, and the note for a change made during that save, so one save runs at a
		// time and the latest ticks are stored last
		kept := slices.Clone(on)
		saving, again := false, ""
		// Stores the filter that matches the ticks, saying what changed. A change that fails to store is undone on the list
		var save func(told string) tea.Cmd
		save = func(told string) tea.Cmd {
			if saving {
				again = told
				return nil
			}
			saving = true
			ticks := slices.Clone(on)
			var picked, dropped []string
			for i, tool := range found {
				if ticks[i] {
					picked = append(picked, tool.GetName())
				} else {
					dropped = append(dropped, tool.GetName())
				}
			}
			request := &mcpv1.SetFilterRequest{Profile: s.profile, Name: server.GetName()}
			switch {
			case len(picked) == len(found):
				request.Clear = true
			case server.GetIncluded() || len(server.GetExclude()) == 0:
				request.Mode, request.Values = "include", keepGlobs(server.GetInclude(), picked, dropped)
			default:
				request.Mode, request.Values = "exclude", keepGlobs(server.GetExclude(), dropped, picked)
			}
			ctx := s.kit.Env.Ctx
			return tui.Async(func() func() tea.Cmd {
				_, err := s.service.SetFilter(ctx, request)
				return func() tea.Cmd {
					saving = false
					if err != nil {
						copy(on, kept)
						again, rows = "", nil
						list.Refresh()
						return s.hub.Fail(lang.Reason(err))
					}
					kept = ticks
					if next := again; next != "" {
						again = ""
						return save(next)
					}
					list.Refresh()
					said := fmt.Sprintf("%s %d of %s are on for new sessions.", told, len(picked), strs.Count(len(found), "tool"))
					return tea.Batch(s.hub.Done(said), s.load(""))
				}
			})
		}
		toggle := func(l *cards.List, i int) tea.Cmd {
			if i < 0 || i >= len(found) {
				return nil
			}
			on[i], rows = !on[i], nil
			l.Refresh()
			state := "off"
			if on[i] {
				state = "on"
			}
			return save(found[i].GetName() + " is now " + state + ".")
		}
		// Ticks or unticks every tool the list shows. While a search is typed, that means only the tools it found
		every := func(state bool) func(*cards.List, int) tea.Cmd {
			return func(l *cards.List, _ int) tea.Cmd {
				changed := 0
				for _, i := range l.Found() {
					if i < len(found) && on[i] != state {
						on[i] = state
						changed++
					}
				}
				word := "off"
				if state {
					word = "on"
				}
				if changed == 0 {
					return s.hub.Done("Every tool shown is " + word + " already.")
				}
				rows = nil
				l.Refresh()
				return save("Turned " + word + " " + strs.Count(changed, "tool") + ".")
			}
		}
		list = cards.NewList(s.kit.Env, cards.ListSpec{
			Title:   "Tools",
			Glyph:   t.Glyphs.Tools,
			Key:     Screen + ":" + server.GetName() + ":tools",
			Context: cards.HubContext,
			Shared:  []string{toolsContext},
			Primary: "hub.use",
			Pick:    true,
			Intro: func() []string {
				return []string{plain(server.GetName()) + " tools that the agent can use in new sessions."}
			},
			Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
			Words:   func(i int) string { return found[i].GetDescription() },
			Rows: func() [][]string {
				t := s.kit.Env.Theme
				if rows != nil && look == t.ID() {
					return rows
				}
				look, rows = t.ID(), make([][]string, len(found))
				for i, tool := range found {
					box := "[ ]"
					if on[i] {
						box = "[x]"
					}
					// The server names and describes its own tools, so both are made safe to draw, as upstream's picker does
					rows[i] = []string{box, plain(tool.GetName()), render.Dim(plain(tool.GetDescription()), t)}
				}
				return rows
			},
			Detail: func(i int) []string {
				if i < 0 || i >= len(found) {
					return nil
				}
				var desc, sizeLine []string
				if text := plain(found[i].GetDescription()); !list.Shows(2) && text != "" {
					if first, _, ok := strings.Cut(text, ". "); ok && first != "" {
						text = first
					}
					// The cut counts characters, so it never splits a character's bytes and leaves a byte that is not UTF-8 to draw
					desc = []string{strs.Full(strs.Fit(text, 120, "..."))}
				}
				if size := r.GetSchemaChars()[found[i].GetName()]; size > 0 {
					sizeLine = []string{render.Dim("Schema size: "+strs.Count(int(size), "character")+".", t)}
				}
				return render.Blocks(desc, sizeLine)
			},
			Empty: func() string { return "No tools yet." },
			Hints: func(_ *cards.List, i int) []wm.Hint {
				if i < 0 || i >= len(found) {
					return nil
				}
				hint := wm.Hint{Action: "hub.use", Label: "enable"}
				if on[i] {
					hint.Label = "disable"
				}
				return []wm.Hint{hint, {Action: "mcp.tools.all"}, {Action: "mcp.tools.none"}}
			},
			Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.use": toggle, "mcp.tools.all": every(true), "mcp.tools.none": every(false)},
		})
		list.ToggleDetail()
		return s.hub.Push(list)
	})
}

// Whether the server's tool filter lets the agent use the tool. An empty filter allows every tool
func allowed(server *mcpv1.Server, tool string) bool {
	if server.GetIncluded() {
		return slices.ContainsFunc(server.GetInclude(), func(pattern string) bool { return match(pattern, tool) })
	}
	return !slices.ContainsFunc(server.GetExclude(), func(pattern string) bool { return match(pattern, tool) })
}

// Builds a filter list after a tick list change: the old patterns that are still valid, then every named tool that no kept pattern already
// matches. For an exclude list the named tools are those left off and the others those left on, and for an include list it is the other
// way round. A pattern that matches any of the other tools is no longer valid, since it would put that tool on the wrong side, so it is
// dropped and the tools it covered are listed by name
func keepGlobs(filter, named, others []string) []string {
	out := []string{}
	for _, pattern := range filter {
		if strings.ContainsAny(pattern, "*?[") && !slices.ContainsFunc(others, func(name string) bool { return match(pattern, name) }) {
			out = append(out, pattern)
		}
	}
	for _, name := range named {
		if !slices.ContainsFunc(out, func(pattern string) bool { return match(pattern, name) }) {
			out = append(out, name)
		}
	}
	return out
}

// Whether a name matches a tool filter entry: a literal name, or a glob with * ? and [...]
func match(pattern, name string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		return pattern == name
	}
	return globMatch([]rune(pattern), []rune(name))
}

func globMatch(p, s []rune) bool {
	for len(p) > 0 {
		switch p[0] {
		case '*':
			for i := len(s); i >= 0; i-- {
				if globMatch(p[1:], s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
		case '[':
			end := slices.Index(p[1:], ']')
			if end < 0 {
				if len(s) == 0 || s[0] != '[' {
					return false
				}
				break
			}
			if len(s) == 0 {
				return false
			}
			class, negate := p[1:end+1], false
			if len(class) > 0 && class[0] == '!' {
				class, negate = class[1:], true
			}
			hit := false
			for i := 0; i < len(class); i++ {
				if i+2 < len(class) && class[i+1] == '-' {
					if class[i] <= s[0] && s[0] <= class[i+2] {
						hit = true
					}
					i += 2
				} else if class[i] == s[0] {
					hit = true
				}
			}
			if hit == negate {
				return false
			}
			p, s = p[end+2:], s[1:]
			continue
		default:
			if len(s) == 0 || s[0] != p[0] {
				return false
			}
		}
		p, s = p[1:], s[1:]
	}
	return len(s) == 0
}
