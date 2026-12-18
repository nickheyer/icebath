package app

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// bindings manages the keyboard shortcuts overlay under General.
type bindings struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	hub      *cards.Hub
	list     *cards.List
	rows     []keys.Action
	titles   map[string]string
	// refresh updates the underlying General page so the Shortcuts count stays current.
	refresh func()
	// Cached table columns, group headings, and search terms keyed by keymap, language, theme, and filter state.
	cells  [][]string
	groups []string
	words  []string
	made   struct {
		ok        bool
		keys      uint64
		words     uint64
		look      theme.ID
		searching bool
	}
	target string
	// Cached per-row detail lines, invalidated when the table rebuilds or the description column toggles.
	details  [][]string
	detailed []bool
	shown    struct {
		ok  bool
		doc bool
	}
}

// where returns the localized heading for a key context.
func where(context string) string {
	return lang.Window().Capital(cmp.Or(lang.Copy("context", context, "about", keys.ContextDoc(context)), context))
}

// keysCommand dispatches /keys subcommands (edit, export, import, reset, reload, option, vi) or opens the shortcuts list.
func keysCommand(kit *tui.Kit, settings configv1connect.ConfigServiceClient, argument string) tea.Cmd {
	bound := kit.Env.Keys
	// Preserve spaces in the file path argument after export or import.
	_, named, _ := strings.Cut(strings.TrimSpace(argument), " ")
	named = strings.TrimSpace(named)
	switch words := strings.Fields(argument); {
	case len(words) == 1 && words[0] == "edit":
		return editKeys(kit, settings)
	case len(words) > 0 && words[0] == "export":
		return exportKeys(kit, named)
	case len(words) > 0 && words[0] == "import" && named != "":
		return importKeys(kit, settings, named)
	case len(words) > 0 && words[0] == "import":
		return kit.WM.Toast("Specify a keymap file to import.", wm.Warn, wm.DefaultToastTTL)
	case len(words) == 1 && words[0] == "reset":
		bound.ResetAll()
		return tea.Batch((&bindings{kit: kit, settings: settings}).save(), kit.WM.Toast("All shortcuts reset to defaults.", wm.Success, wm.DefaultToastTTL))
	case len(words) == 1 && words[0] == "reload":
		return tui.Async(func() func() tea.Cmd {
			// Resolve ${VAR} references before parsing the saved keymap.
			value, err := app.Used(kit.Env.Ctx, settings, appconfig.Keys, "")
			saved := map[string][]string{}
			if err == nil {
				err = yaml.Unmarshal([]byte(value), &saved)
			}
			return func() tea.Cmd {
				if err != nil {
					return kit.WM.Toast("Could not read shortcuts: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
				}
				// Reset defaults and unbind known saved actions first so swapped keys apply cleanly. Unknown actions stay parked until their screens load.
				bound.ResetAll()
				ids := slices.Sorted(maps.Keys(saved))
				for _, id := range ids {
					if _, known := bound.Action(id); known {
						bound.Unbind(id)
					}
				}
				var refused []string
				for _, id := range ids {
					if _, known := bound.Action(id); !known {
						continue
					}
					if err := bound.Set(id, saved[id]); err != nil {
						bound.Reset(id)
						refused = append(refused, strs.Capital(strings.TrimSuffix(refusal(err), "."))+".")
					}
				}
				msg := "Reloaded shortcuts (" + strs.Count(len(saved), "key") + " customized)."
				if len(refused) > 0 {
					return tea.Batch(rebound, kit.WM.Toast(msg+" Restored defaults for: "+strings.Join(refused, " "), wm.Warn, wm.DefaultToastTTL))
				}
				return tea.Batch(rebound, kit.WM.Toast(msg, wm.Success, wm.DefaultToastTTL))
			}
		})
	case len(words) == 2 && words[0] == "option" && (words[1] == "on" || words[1] == "off"):
		return keep(kit, settings, appconfig.Option, strconv.FormatBool(words[1] == "on"))
	case len(words) > 0 && words[0] == "option":
		return kit.WM.Toast("Specify on or off for Option as Alt.", wm.Warn, wm.DefaultToastTTL)
	case len(words) == 2 && words[0] == "vi" && (words[1] == "on" || words[1] == "off"):
		return keep(kit, settings, appconfig.Vim, strconv.FormatBool(words[1] == "on"))
	case len(words) > 0 && words[0] == "vi":
		return kit.WM.Toast("Specify on or off for Vi keys.", wm.Warn, wm.DefaultToastTTL)
	}
	return kit.Open(generalScreen, strings.TrimSpace(atKeys+" "+argument))
}

// refusal strips the internal prefix from a keymap validation error.
func refusal(err error) string {
	return strings.TrimPrefix(err.Error(), "keys: ")
}

// push opens the shortcuts overlay filtered or focused on target.
func (b *bindings) push(target string) tea.Cmd {
	bound := b.kit.Env.Keys
	b.target = target
	b.table()
	t := b.kit.Env.Theme
	b.list = cards.NewList(b.kit.Env, cards.ListSpec{
		Title:   "Shortcuts",
		Glyph:   t.Glyphs.Keys,
		Key:     "keys",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    b.table,
		Group:   func(i int) string { return b.groups[i] },
		Words:   func(i int) string { return b.words[i] },
		Detail:  b.detail,
		Facts:   b.facts,
		Empty:   func() string { return "No shortcuts yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(b.rows) {
				return nil
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.add", Label: "add"}}
			switch id := b.rows[i].ID; {
			case !bound.AtDefault(id):
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
			case len(bound.Keys(id)) > 0:
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "clear"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return b.ask(b.rows[i], nil) },
			"hub.add": func(_ *cards.List, i int) tea.Cmd { return b.ask(b.rows[i], bound.Keys(b.rows[i].ID)) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				action := b.rows[i]
				if !bound.AtDefault(action.ID) {
					l.Confirm(cards.Question{Text: "Reset shortcut for " + b.title(action) + "? " + b.defaults(action), Verb: "Reset"}, func() tea.Cmd {
						return b.set(action, action.Default, b.title(action)+" reset to default.")
					})
					return nil
				}
				if len(bound.Keys(action.ID)) == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Clear shortcuts for " + b.title(action) + "? It will be unbound.", Verb: "Clear"}, func() tea.Cmd {
					return b.set(action, nil, "Cleared shortcut for "+b.title(action)+".")
				})
				return nil
			},
		},
	})
	b.list.ToggleDetail()
	cmd := b.hub.Push(b.list)
	if _, action := bound.Action(target); action {
		b.list.Select(slices.IndexFunc(b.rows, func(row keys.Action) bool { return row.ID == target }))
	} else {
		b.list.Filter(target)
	}
	return cmd
}

// table builds and caches shortcut rows, rebuilding only when keybindings, language, theme, or search state change.
func (b *bindings) table() [][]string {
	bound, t := b.kit.Env.Keys, b.kit.Env.Theme
	searching := b.list != nil && b.list.Query() != ""
	if m := &b.made; m.ok && m.keys == bound.Version() && m.words == lang.Version() && m.look == t.ID() && m.searching == searching {
		return b.cells
	}
	b.made.ok, b.made.keys, b.made.words, b.made.look, b.made.searching = true, bound.Version(), lang.Version(), t.ID(), searching
	b.titles = map[string]string{}
	for _, command := range b.kit.WM.Commands() {
		if command.Title != "" {
			b.titles[command.ID] = command.TitleText()
		}
	}
	all := arrange(bound.Actions())
	if !searching {
		hasRefused := map[string]bool{}
		for _, refused := range bound.Refused() {
			hasRefused[refused.Action] = true
		}
		all = slices.DeleteFunc(all, func(a keys.Action) bool {
			return strings.HasPrefix(a.ID, "open.") && len(bound.Keys(a.ID)) == 0 && len(a.Default) == 0 && !hasRefused[a.ID] && a.ID != b.target
		})
	}
	b.rows = all
	b.cells, b.groups, b.words = make([][]string, len(b.rows)), make([]string, len(b.rows)), make([]string, len(b.rows))
	for i, action := range b.rows {
		chords := bound.Sequences(action.ID)
		if chords != "" && !bound.AtDefault(action.ID) {
			chords = render.Cool(chords, t)
		}
		b.cells[i] = []string{b.title(action), chords, render.Dim(action.DocText(), t)}
		b.groups[i] = where(action.Context)
		b.words[i] = b.groups[i] + " " + action.ID
	}
	b.details, b.detailed = make([][]string, len(b.rows)), make([]bool, len(b.rows))
	return b.cells
}

// detail returns cached description lines for row i, rebuilding when the table changes or the description column toggles.
func (b *bindings) detail(i int) []string {
	if i < 0 || i >= len(b.rows) || i >= len(b.details) {
		return nil
	}
	doc := !b.list.Shows(2)
	if s := &b.shown; !s.ok || s.doc != doc {
		s.ok, s.doc = true, doc
		clear(b.details)
		clear(b.detailed)
	}
	if !b.detailed[i] {
		b.details[i], b.detailed[i] = b.lines(b.rows[i], doc), true
	}
	return b.details[i]
}

// lines returns the action description when the description column is hidden.
func (b *bindings) lines(action keys.Action, doc bool) []string {
	if doc && action.DocText() != "" {
		return []string{strings.TrimSuffix(action.DocText(), ".") + "."}
	}
	return nil
}

// facts returns context and default key metadata for row i when filtering or customized.
func (b *bindings) facts(i int) []render.Fact {
	if i < 0 || i >= len(b.rows) {
		return nil
	}
	bound, action := b.kit.Env.Keys, b.rows[i]
	var facts []render.Fact
	if b.list.Query() != "" {
		facts = append(facts, render.Fact{Label: "Works in", Value: where(action.Context)})
	}
	if !bound.AtDefault(action.ID) {
		shown := make([]string, len(action.Default))
		for i, chord := range action.Default {
			shown[i] = spelled(bound, action, chord)
		}
		facts = append(facts, render.Fact{Label: "Default", Value: cmp.Or(strings.Join(shown, ", "), "No shortcut")})
	}
	for _, refused := range bound.Refused() {
		if refused.Action != action.ID {
			continue
		}
		chord := spelled(bound, action, refused.Chord)
		why := strings.TrimSuffix(strings.TrimSpace(refused.Why), ".")
		var value string
		switch {
		case chord != "" && !strings.HasPrefix(why, chord):
			value = chord + ": " + why + "."
		case why != "":
			value = strs.Capital(why) + "."
		default:
			value = chord
		}
		facts = append(facts, render.Fact{Label: "Not applied", Value: value})
	}
	return facts
}

// defaults describes the default keybinding for the reset confirmation prompt.
func (b *bindings) defaults(action keys.Action) string {
	if len(action.Default) == 0 {
		return "This action will be unbound."
	}
	shown := make([]string, len(action.Default))
	for i, chord := range action.Default {
		shown[i] = spelled(b.kit.Env.Keys, action, chord)
	}
	return "Default: " + strs.And(shown) + "."
}

// arrange orders actions: palette and leader first, screen openers next, remaining global actions, then other contexts in registration order.
func arrange(actions []keys.Action) []keys.Action {
	rank := func(action keys.Action) int {
		switch {
		case action.ID == "palette", action.ID == keys.LeaderID:
			return 0
		case strings.HasPrefix(action.ID, "open."):
			return 1
		case action.Context == keys.Global:
			return 2
		}
		return 3
	}
	// Rank each context by first-seen registration order.
	places := map[string]int{}
	for _, action := range actions {
		if _, known := places[action.Context]; !known {
			places[action.Context] = len(places)
		}
	}
	place := func(action keys.Action) int {
		if action.Context == keys.Global {
			return -1
		}
		return places[action.Context]
	}
	slices.SortStableFunc(actions, func(a, c keys.Action) int {
		return cmp.Or(cmp.Compare(place(a), place(c)), cmp.Compare(rank(a), rank(c)))
	})
	return actions
}

func (b *bindings) title(action keys.Action) string {
	if title := b.titles[action.ID]; title != "" && action.Context == keys.Global {
		return title
	}
	return strs.Capital(action.LabelText())
}

// ask starts key capture for action, appending to existing keys.
func (b *bindings) ask(action keys.Action, kept []string) tea.Cmd {
	return b.record(action, kept)
}

// record prompts for a new key chord, retrying on invalid keys and confirming before stealing a bound chord.
func (b *bindings) record(action keys.Action, kept []string) tea.Cmd {
	// Leader actions only capture the key following the leader prefix.
	prompt := "Press the new key for " + b.title(action) + "."
	if lead := b.kit.Env.Keys.Display(keys.LeaderID); action.Context == keys.Leader && lead != "" {
		prompt = "Press key after " + lead + " for " + b.title(action) + "."
	}
	b.list.Capture(prompt, func(chord string) tea.Cmd {
		if why := b.refuses(action, chord); why != "" {
			return tea.Batch(b.hub.Fail(why), b.record(action, kept))
		}
		pressed := spelled(b.kit.Env.Keys, action, chord)
		holder := b.kit.Env.Keys.Holder(action.ID, chord)
		if holder == "" {
			return b.set(action, append(slices.Clone(kept), chord), "Bound "+pressed+" to "+b.title(action)+".")
		}
		other, _ := b.kit.Env.Keys.Action(holder)
		b.list.Confirm(cards.Question{Text: pressed + " is bound to " + b.title(other) + ". Reassign to " + b.title(action) + "?", Verb: "Move"}, func() tea.Cmd {
			rest := slices.DeleteFunc(b.kit.Env.Keys.Keys(holder), func(held string) bool { return held == chord })
			if err := b.kit.Env.Keys.Set(holder, rest); err != nil {
				return b.hub.Fail("Could not reassign key: " + strs.Capital(strings.TrimSuffix(refusal(err), ".")) + ".")
			}
			return b.set(action, append(slices.Clone(kept), chord), "Bound "+pressed+" to "+b.title(action)+" (unbound from "+b.title(other)+").")
		})
		return nil
	})
	return nil
}

// refuses returns a user-facing reason if chord cannot be bound to action.
func (b *bindings) refuses(action keys.Action, chord string) string {
	if why := b.kit.Env.Keys.Refuses(action.ID, chord); why != "" {
		return "Cannot use " + spelled(b.kit.Env.Keys, action, chord) + ": " + strings.TrimSuffix(why, ".") + "."
	}
	return ""
}

// set updates action's keybindings, refreshes the list, and persists changes.
func (b *bindings) set(action keys.Action, chords []string, msg string) tea.Cmd {
	if err := b.kit.Env.Keys.Set(action.ID, chords); err != nil {
		return b.hub.Fail("Cannot use that key: " + strs.Capital(strings.TrimSuffix(refusal(err), ".")) + ".")
	}
	b.list.Refresh()
	if b.refresh != nil {
		b.refresh()
	}
	return tea.Batch(b.save(), b.hub.Done(msg))
}

// save writes customized shortcuts to config and notifies cards to rebind keys.
func (b *bindings) save() tea.Cmd {
	// Preserve parked bindings for disabled screens/plugins until they return.
	changed := b.kit.Env.Keys.Parked()
	for _, action := range b.kit.Env.Keys.Actions() {
		if !b.kit.Env.Keys.AtDefault(action.ID) {
			changed[action.ID] = b.kit.Env.Keys.Keys(action.ID)
		}
	}
	return tea.Batch(rebound, tui.Async(func() func() tea.Cmd {
		ctx := b.kit.Env.Ctx
		// Preserve raw ${VAR} references when an action's active keys still match the resolved config value.
		var written map[string]any
		var used map[string][]string
		if kept, err := b.settings.Get(ctx, &configv1.GetRequest{Key: appconfig.Keys}); err == nil {
			yaml.Unmarshal([]byte(kept.GetSetting().GetValue()), &written)
		}
		if value, err := app.Used(ctx, b.settings, appconfig.Keys, ""); err == nil {
			yaml.Unmarshal([]byte(value), &used)
		}
		text, err := yaml.Marshal(keptAsWritten(changed, written, used))
		if err == nil {
			_, err = b.settings.Set(ctx, &configv1.SetRequest{Key: appconfig.Keys, Value: string(text)})
		}
		return func() tea.Cmd {
			if err != nil {
				return b.kit.WM.Toast("Could not save shortcuts: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
			}
			return nil
		}
	}))
}

// keptAsWritten returns the YAML map to persist, preserving raw ${VAR} entries when active bindings match resolved values.
func keptAsWritten(changed map[string][]string, written map[string]any, used map[string][]string) map[string]any {
	sent := make(map[string]any, len(changed))
	for id, chords := range changed {
		sent[id] = chords
		if held, ok := written[id]; ok && slices.Equal(used[id], chords) {
			sent[id] = held
		}
	}
	return sent
}
