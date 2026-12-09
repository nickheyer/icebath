package app

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Allowed table entry names: lower case letters, digits, - and _, starting with a letter or digit
var entryName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Why a name typed for a new entry can't be kept, empty when it can
func nameRefused(typed, noun string, held map[string]any) string {
	name := strings.ToLower(strings.TrimSpace(typed))
	switch {
	case name == "":
		return ""
	case !entryName.MatchString(name):
		return "Use lower case letters, digits, - and _, starting with a letter or digit."
	}
	if _, taken := held[name]; taken {
		return "There is " + article(noun) + " " + noun + " named " + name + " already."
	}
	return ""
}

// Indefinite article that goes before a noun: an before a vowel, otherwise a
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(noun[0])) {
		return "an"
	}
	return "a"
}

// Keeps one table entry under its own key through the settings service and its owner's checks, null removing it, then reads the
// settings again and runs then. An entry with a dot in its name, which a key can't name, is written with the whole table
func (p *agentPage) keepEntry(table, name, value string, then func() tea.Cmd) tea.Cmd {
	key := table + "." + name
	if strings.Contains(name, ".") {
		whole := maps.Clone(groupOf(p.options.Setting(table).GetValue()))
		if whole == nil {
			whole = map[string]any{}
		}
		var entry any
		if err := yaml.Unmarshal([]byte(value), &entry); err != nil {
			return p.hub.Fail(err.Error())
		}
		if entry == nil {
			delete(whole, name)
		} else {
			whole[name] = entry
		}
		encoded, err := yaml.Marshal(whole)
		if err != nil {
			return p.hub.Fail(err.Error())
		}
		key, value = table, strings.TrimSpace(string(encoded))
	}
	p.hub.Busy("Saving...")
	return tui.Async(func() func() tea.Cmd {
		_, err := p.d.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: key, Value: value})
		return func() tea.Cmd {
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			p.hub.Quiet()
			return p.options.Load(then)
		}
	})
}

// A table setting's entries by name, and the sorted list of names
func entriesOf(setting *configv1.Setting) (map[string]any, []string) {
	held := groupOf(setting.GetValue())
	return held, slices.Sorted(maps.Keys(held))
}

// An entry field's text, trimmed, or an empty string when the entry has no text in that field
func fieldText(entry any, field string) string {
	group, ok := entry.(map[string]any)
	if !ok {
		return ""
	}
	if text, ok := group[field].(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

// Model shortcuts page: each shortcut with the model it stands for, and a last row that adds a shortcut. When open is the name of a
// stored shortcut, its page opens over the list
func (p *agentPage) shortcuts(open string) tea.Cmd {
	t := p.kit.Env.Theme
	names := map[string]string{}
	setting := func() *configv1.Setting { return p.options.Setting(agentconfig.Aliases) }
	var list *cards.List
	list = pageList(p.kit, pageSpec{
		title: "Model shortcuts",
		key:   agentScreen + ":shortcuts",
		intro: func() []string { return []string{"Short names you can use in place of a model's full name."} },
		rows: func() []pageRow {
			held, order := entriesOf(setting())
			var rows []pageRow
			for _, name := range order {
				rows = append(rows, pageRow{cells: []string{name, "", render.Dim(shortcutWords(held[name], names), t)},
					detail: []string{"Type /model " + name + " to use it in a session."}, words: shortcutWords(held[name], names),
					hints: []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}},
					use:   func(*cards.List) tea.Cmd { return p.shortcut(name, names) },
					remove: func(l *cards.List) tea.Cmd {
						return p.removeShortcut(l, name)
					}})
			}
			return append(rows, addRow(p.kit, "", "Add a shortcut", "A short name for a model, which /model takes.",
				func() tea.Cmd { return p.addShortcut(list) }))
		},
		add:  func() tea.Cmd { return p.addShortcut(list) },
		made: p.made,
	})
	p.options.Watch(list)
	pushed := p.hub.Push(list)
	// When open is the name of a stored shortcut, its page opens over the list
	var page tea.Cmd
	if held, _ := entriesOf(setting()); held[open] != nil {
		page = p.shortcut(open, names)
	}
	ctx, profile := p.kit.Env.Ctx, p.profile
	return tea.Batch(pushed, page, tui.Async(func() func() tea.Cmd {
		read := p.d.providerNames(ctx, profile)
		return func() tea.Cmd {
			maps.Copy(names, read)
			p.moved++
			list.Refresh()
			return nil
		}
	}))
}

// Row text for the model a shortcut stands for: the model and its provider, each only when the shortcut sets it
func shortcutWords(entry any, names map[string]string) string {
	said := []string{fieldText(entry, "model")}
	if name := fieldText(entry, "provider"); name != "" {
		said = append(said, cmp.Or(names[name], name))
	}
	return strings.Join(slices.DeleteFunc(said, func(part string) bool { return part == "" }), " · ")
}

// Adds a shortcut in two steps, its name and then its model, and keeps it once the model is picked
func (p *agentPage) addShortcut(list *cards.List) tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a shortcut")
	held, _ := entriesOf(p.options.Setting(agentconfig.Aliases))
	field := cards.Field{ID: "name", Label: "Shortcut name", Required: true, Help: "The short name you type with /model.",
		Check: func(typed string) string { return nameRefused(typed, "shortcut", held) }}
	return f.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		name := strings.ToLower(strings.TrimSpace(values["name"]))
		ask := tui.Ask{Title: name + " model", Intro: []string{"The model for the alias " + name + "."}, Profile: p.profile, Verb: "Add",
			Values: map[string]string{}}
		ask.Done = func(picked map[string]string) tea.Cmd {
			provider, model := plain(picked[providerconfig.AskProvider]), plain(picked[providerconfig.AskModel])
			if model == "" {
				return p.hub.Fail("Choose a model for the shortcut " + name + ".")
			}
			value := "{model: " + yamlText(model)
			if provider != "" {
				value += ", provider: " + yamlText(provider)
			}
			return p.keepEntry(agentconfig.Aliases, name, value+"}", func() tea.Cmd {
				list.Refresh()
				_, order := entriesOf(p.options.Setting(agentconfig.Aliases))
				list.Select(slices.Index(order, name))
				return tea.Batch(f.End(), p.hub.Done("Added the shortcut "+name+"."))
			})
		}
		cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
		return cmd
	})
}

// Asks before a shortcut is removed, then removes it
func (p *agentPage) removeShortcut(l *cards.List, name string) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove the shortcut " + name + "? /model " + name + " no longer works.", Verb: "Remove", Deletes: true},
		func() tea.Cmd {
			return p.keepEntry(agentconfig.Aliases, name, "null", func() tea.Cmd {
				return tea.Batch(p.closeView(agentScreen+":shortcut:"+name), p.hub.Done("Removed the shortcut "+name+"."))
			})
		})
	return nil
}

// Closes the view with the key while the hub holds it on top of the trail
func (p *agentPage) closeView(key string) tea.Cmd {
	if top, ok := p.hub.Top().(interface{ Key() string }); ok && top.Key() == key {
		return p.hub.Pop()
	}
	return nil
}

// A shortcut's page: what it stands for, then all its fields on one page, including rare ones such as its own address and key. Then Remove
func (p *agentPage) shortcut(name string, names map[string]string) tea.Cmd {
	var list *cards.List
	list = pageList(p.kit, pageSpec{
		title: name,
		key:   agentScreen + ":shortcut:" + name,
		// The frame's trailer shows the shortcut's target, so changing its model on the page does not move any row
		status: func() string {
			held, _ := entriesOf(p.options.Setting(agentconfig.Aliases))
			return "Stands for " + shortcutWords(held[name], names)
		},
		made: p.made,
		rows: func() []pageRow {
			// A shortcut sets a model and its provider, and this page shows all its fields
			everyday, rare := p.options.Entry(agentconfig.Aliases, name)
			rows := optionRows(p.options, "", append(everyday, rare...)...)
			return append(rows, pageRow{cells: []string{"Remove", "", ""}, detail: []string{"Take the shortcut " + name + " out of icebath."},
				hints: []wm.Hint{{Action: "hub.use", Label: "remove"}}, use: func(l *cards.List) tea.Cmd { return p.removeShortcut(l, name) }})
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}

// personalityWords returns what a personality says of itself, whole on one line: its description, otherwise all it tells the agent. A row
// shows it whole where it fits, and the list moves it to the row's detail where it does not.
func personalityWords(entry any) string {
	if text, ok := entry.(string); ok {
		return strs.Line(text)
	}
	for _, field := range []string{"description", "system_prompt", "tone", "style"} {
		if text := fieldText(entry, field); text != "" {
			return strs.Line(text)
		}
	}
	return ""
}

// Your personalities page: each personality with a line describing it, and a last row that adds a personality. When open is the name of a
// stored personality, its page opens over the list
func (p *agentPage) personalities(open string) tea.Cmd {
	t := p.kit.Env.Theme
	setting := func() *configv1.Setting { return p.options.Setting(agentconfig.Personalities) }
	var list *cards.List
	list = pageList(p.kit, pageSpec{
		title: "Your personalities",
		key:   agentScreen + ":personalities",
		intro: func() []string { return []string{"Custom personalities that you can pick by name."} },
		rows: func() []pageRow {
			held, order := entriesOf(setting())
			var rows []pageRow
			for _, name := range order {
				words := personalityWords(held[name])
				rows = append(rows, pageRow{cells: []string{name, "", render.Dim(words, t)}, detail: []string{p.personalityState(name)}, words: words,
					hints: []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}},
					use:   func(*cards.List) tea.Cmd { return p.personality(name) },
					remove: func(l *cards.List) tea.Cmd {
						return p.removePersonality(l, name)
					}})
			}
			return append(rows, addRow(p.kit, "", "Add a personality", "A custom personality: its name and its instructions for the agent.",
				func() tea.Cmd { return p.addPersonality(list) }))
		},
		add:  func() tea.Cmd { return p.addPersonality(list) },
		made: p.made,
	})
	p.options.Watch(list)
	// When open is the name of a stored personality, its page opens over the list
	if held, _ := entriesOf(setting()); held[open] != nil {
		return tea.Batch(p.hub.Push(list), p.personality(open))
	}
	return p.hub.Push(list)
}

// Personality setting value for new sessions, exactly as written: a name, an empty string when no personality is set, or text that refers
// to a variable as ${NAME}, which stays in that form and never turns into the variable's value
func (p *agentPage) persona() string {
	return plain(p.options.Setting(agentconfig.Personality).GetValue())
}

// Whether new sessions use the personality, as a sentence
func (p *agentPage) personalityState(name string) string { return personaState(p.persona(), name) }

// Whether new sessions use the named personality, as a sentence. A setting that names a variable appears in the sentence as written
func personaState(persona, name string) string {
	switch {
	case config.Referencing(persona):
		return "New sessions use the personality specified by " + persona + "."
	case persona == name:
		return "New sessions use this personality."
	}
	return "New sessions don't use this personality."
}

// Question asked before the named personality is removed, and whether new sessions use it, in which case removing it also sets the
// personality back to none. A setting that names a variable is left as written
func personaRemoval(persona, name string) (string, bool) {
	switch {
	case persona == name:
		return "Remove the personality " + name + "? New sessions go back to the agent's own tone.", true
	case config.Referencing(persona):
		return "Remove the personality " + name + "? If " + persona + " is set to it, new sessions go back to the agent's default tone.", false
	}
	return "Remove the personality " + name + "? It is not in use.", false
}

// Adds a personality in two steps, its name and then what it tells the agent, and keeps it once both are given
func (p *agentPage) addPersonality(list *cards.List) tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a personality")
	held, _ := entriesOf(p.options.Setting(agentconfig.Personalities))
	field := cards.Field{ID: "name", Label: "Personality name", Required: true,
		Check: func(typed string) string {
			if neutral := strings.ToLower(strings.TrimSpace(typed)); slices.Contains([]string{"none", "default", "neutral"}, neutral) {
				return neutral + " is reserved. Pick another name."
			}
			return nameRefused(typed, "personality", held)
		}}
	return f.Ask("", []cards.Field{field}, "Next", func(values map[string]string) tea.Cmd {
		name := strings.ToLower(strings.TrimSpace(values["name"]))
		instructions := cards.Field{ID: "instructions", Label: "Instructions", Required: true,
			Help: "Describe the agent's role, behavior, and style."}
		return f.Ask("", []cards.Field{instructions}, "Add", func(values map[string]string) tea.Cmd {
			text := strings.TrimSpace(values["instructions"])
			return p.keepEntry(agentconfig.Personalities, name, "{system_prompt: "+yamlText(text)+"}", func() tea.Cmd {
				list.Refresh()
				_, order := entriesOf(p.options.Setting(agentconfig.Personalities))
				list.Select(slices.Index(order, name))
				return tea.Batch(f.End(), p.hub.Done("Added the personality "+name+"."))
			})
		})
	})
}

// Asks before a personality is removed, then removes it. New sessions that used it go back to the agent's own tone
func (p *agentPage) removePersonality(l *cards.List, name string) tea.Cmd {
	text, inUse := personaRemoval(p.persona(), name)
	l.Confirm(cards.Question{Text: text, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		return p.keepEntry(agentconfig.Personalities, name, "null", func() tea.Cmd {
			closed, said := p.closeView(agentScreen+":personality:"+name), "Removed the personality "+name+"."
			if !inUse {
				return tea.Batch(closed, p.hub.Done(said))
			}
			return tea.Batch(closed, p.keepPersonality("", said))
		})
	})
	return nil
}

// Sets the personality for new sessions through the settings service. An empty name sets the agent's own tone. Reports said as done once
// the setting is kept, and tells the screens that follow the setting
func (p *agentPage) keepPersonality(name, said string) tea.Cmd {
	value := quoted(name)
	return tui.Async(func() func() tea.Cmd {
		_, err := p.d.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: agentconfig.Personality, Value: value})
		return func() tea.Cmd {
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return tea.Batch(p.hub.Done(said), p.kit.Changed(agentconfig.Personality, value), p.options.Load(nil))
		}
	})
}

// A personality's page: whether new sessions use it, the row that makes them use it, what it tells the agent, its advanced settings, then
// Remove
func (p *agentPage) personality(name string) tea.Cmd {
	var list *cards.List
	list = pageList(p.kit, pageSpec{
		title: name,
		key:   agentScreen + ":personality:" + name,
		// The frame's trailer says whether new sessions use it, so choosing it on the page does not move any row
		status: func() string { return strings.TrimSuffix(p.personalityState(name), ".") },
		made:   p.made,
		rows: func() []pageRow {
			var rows []pageRow
			if p.persona() != name {
				rows = append(rows, pageRow{cells: []string{"Use it in new sessions", "", ""}, detail: []string{"Make it the personality of new sessions."},
					hints: []wm.Hint{{Action: "hub.use", Label: "use"}},
					use: func(*cards.List) tea.Cmd {
						return p.keepPersonality(name, fmt.Sprintf("Personality is now %s.", strs.Capital(name)))
					}})
			}
			everyday, _ := p.options.Entry(agentconfig.Personalities, name)
			rows = append(rows, optionRows(p.options, "", everyday...)...)
			cells, open, ok := p.options.EntryAdvanced(agentconfig.Personalities, name)
			rows = append(rows, advancedRow(cells, open, ok, "Advanced settings.")...)
			return append(rows, pageRow{cells: []string{"Remove", "", ""}, detail: []string{"Remove the personality " + name + " from this profile."},
				hints: []wm.Hint{{Action: "hub.use", Label: "remove"}}, use: func(l *cards.List) tea.Cmd { return p.removePersonality(l, name) }})
		},
	})
	p.options.Watch(list)
	return p.hub.Push(list)
}
