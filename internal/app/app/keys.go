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

// bindings is the keyboard shortcuts page under General
type bindings struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	hub      *cards.Hub
	list     *cards.List
	rows     []keys.Action
	titles   map[string]string
	// refresh draws the General page under the shortcuts again, so the shortcuts row there shows the new count of changed keys
	refresh func()
	// cells, groups and words keep the cells, the group heading and the search words for each row from the last build. made records the
	// keys version, the language version, the style and the search state at that build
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
	// details has each row's detail lines since the rows were made, detailed marks each row with made lines, and shown says whether the
	// lines were made while the action's description column was hidden
	details  [][]string
	detailed []bool
	shown    struct {
		ok  bool
		doc bool
	}
}

// where returns the heading that describes where the keys in a context work
func where(context string) string {
	return lang.Window().Capital(cmp.Or(lang.Copy("context", context, "about", keys.ContextDocs[context]), context))
}

// keysCommand answers /keys. Alone or with words to search, it opens the keyboard shortcuts over the General page. edit, export and import
// work on the keymap as a file (keymap.go). reset, reload, option on or off and vi on or off are shortcuts, and each reports its result in
// one line
func keysCommand(kit *tui.Kit, settings configv1connect.ConfigServiceClient, argument string) tea.Cmd {
	bound := kit.Env.Keys
	// The file named after export or import, as typed, spaces and all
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
		return kit.WM.Toast("Give the keymap file to import.", wm.Warn, wm.DefaultToastTTL)
	case len(words) == 1 && words[0] == "reset":
		bound.ResetAll()
		return tea.Batch((&bindings{kit: kit, settings: settings}).save(), kit.WM.Toast("All shortcuts reset to defaults.", wm.Success, wm.DefaultToastTTL))
	case len(words) == 1 && words[0] == "reload":
		return tui.Async(func() func() tea.Cmd {
			// The keys come in their used form: every ${NAME} in them is replaced by the value of its variable
			value, err := app.Used(kit.Env.Ctx, settings, appconfig.Keys, "")
			saved := map[string][]string{}
			if err == nil {
				err = yaml.Unmarshal([]byte(value), &saved)
			}
			return func() tea.Cmd {
				if err != nil {
					return kit.WM.Toast("Could not read your shortcuts: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
				}
				// The reload works like the app start: every saved action first drops its default keys, so two actions that trade keys
				// both get them. A saved key for an action that no current screen offers waits for the screen that adds that action. A key
				// that the key map refuses leaves its action on the default keys, and the other keys still load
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
				told := "Reloaded your shortcuts, with " + strs.Count(len(saved), "key") + " changed from the defaults."
				if len(refused) > 0 {
					return tea.Batch(rebound, kit.WM.Toast(told+" Left on their defaults: "+strings.Join(refused, " "), wm.Warn, wm.DefaultToastTTL))
				}
				return tea.Batch(rebound, kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL))
			}
		})
	case len(words) == 2 && words[0] == "option" && (words[1] == "on" || words[1] == "off"):
		return keep(kit, settings, appconfig.Option, strconv.FormatBool(words[1] == "on"))
	case len(words) > 0 && words[0] == "option":
		return kit.WM.Toast("Give on or off to set Option as Alt.", wm.Warn, wm.DefaultToastTTL)
	case len(words) == 2 && words[0] == "vi" && (words[1] == "on" || words[1] == "off"):
		return keep(kit, settings, appconfig.Vim, strconv.FormatBool(words[1] == "on"))
	case len(words) > 0 && words[0] == "vi":
		return kit.WM.Toast("Give on or off to set Vi keys.", wm.Warn, wm.DefaultToastTTL)
	}
	return kit.Open(generalScreen, strings.TrimSpace(atKeys+" "+argument))
}

// refusal returns the reason a key can't be used, worded for the user
func refusal(err error) string {
	return strings.TrimPrefix(err.Error(), "keys: ")
}

// Lists every shortcut over the hub, searched for the words, or on the action they name with nothing typed into the search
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
					l.Confirm(cards.Question{Text: "Reset the shortcut for " + b.title(action) + "? " + b.defaults(action), Verb: "Reset"}, func() tea.Cmd {
						return b.set(action, action.Default, b.title(action)+" is back to its default key.")
					})
					return nil
				}
				if len(bound.Keys(action.ID)) == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Clear the shortcuts for " + b.title(action) + "? This action will have no shortcut.", Verb: "Clear"}, func() tea.Cmd {
					return b.set(action, nil, b.title(action)+" has no shortcut now.")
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

// table returns the cells for every shortcut. It makes them again only after the keys, the app language, the style or the search state
// changed, and otherwise returns the same cells as before, which the list treats as unchanged rows. A rebuild also lists the actions again,
// so actions that a screen added or removed since the last build appear or disappear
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
		all = slices.DeleteFunc(all, func(a keys.Action) bool {
			return strings.HasPrefix(a.ID, "open.") && len(bound.Keys(a.ID)) == 0 && len(a.Default) == 0 && a.ID != b.target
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

// detail returns the detail lines about row i's shortcut. It makes each row's lines once, and again after the rows are made again or the
// action's description column shows or hides.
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

// lines returns the detail line about an action's shortcut: what the action does, when its own column is hidden.
func (b *bindings) lines(action keys.Action, doc bool) []string {
	if doc && action.DocText() != "" {
		return []string{strings.TrimSuffix(action.DocText(), ".") + "."}
	}
	return nil
}

// facts returns the labeled values about row i's shortcut: where it works while a search hides the group headings, and its default keys
// after it was changed.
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
	return facts
}

// defaults returns the second sentence of the reset question, which lists the default keys for the action
func (b *bindings) defaults(action keys.Action) string {
	if len(action.Default) == 0 {
		return "This action will have no shortcut."
	}
	shown := make([]string, len(action.Default))
	for i, chord := range action.Default {
		shown[i] = spelled(b.kit.Env.Keys, action, chord)
	}
	return "Its shortcut goes back to " + strs.And(shown) + "."
}

// Actions in the order the screen lists them: those that work everywhere first, the palette, the leader and the screens leading, then every
// other place in the order its first action was registered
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
	// places ranks each place by when its first action was registered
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

// Records the next key pressed for the action, after the keys kept, asking first when another action holds it
func (b *bindings) ask(action keys.Action, kept []string) tea.Cmd {
	return b.record(action, kept)
}

// record captures a key for the action after the keys kept. A key the action can't use raises a toast with the reason, and the same prompt
// waits for another key.
func (b *bindings) record(action keys.Action, kept []string) tea.Cmd {
	// For an action after the leader, the prompt asks only for the key that follows the leader key
	prompt := "Press the new key for " + b.title(action) + "."
	if lead := b.kit.Env.Keys.Display(keys.LeaderID); action.Context == keys.Leader && lead != "" {
		prompt = "Press the key that follows " + lead + " for " + b.title(action) + "."
	}
	b.list.Capture(prompt, func(chord string) tea.Cmd {
		if why := b.refuses(action, chord); why != "" {
			return tea.Batch(b.hub.Fail(why), b.record(action, kept))
		}
		pressed := spelled(b.kit.Env.Keys, action, chord)
		holder := b.kit.Env.Keys.Holder(action.ID, chord)
		if holder == "" {
			return b.set(action, append(slices.Clone(kept), chord), pressed+" now runs "+b.title(action)+".")
		}
		other, _ := b.kit.Env.Keys.Action(holder)
		b.list.Confirm(cards.Question{Text: pressed + " runs " + b.title(other) + " now. Move it to " + b.title(action) + "?", Verb: "Move"}, func() tea.Cmd {
			rest := slices.DeleteFunc(b.kit.Env.Keys.Keys(holder), func(held string) bool { return held == chord })
			if err := b.kit.Env.Keys.Set(holder, rest); err != nil {
				return b.hub.Fail("The key could not be moved. " + strs.Capital(strings.TrimSuffix(refusal(err), ".")) + ".")
			}
			return b.set(action, append(slices.Clone(kept), chord), pressed+" now runs "+b.title(action)+" instead of "+b.title(other)+".")
		})
		return nil
	})
	return nil
}

// Why the action can't take the key, as a sentence, empty when it can
func (b *bindings) refuses(action keys.Action, chord string) string {
	if why := b.kit.Env.Keys.Refuses(action.ID, chord); why != "" {
		return spelled(b.kit.Env.Keys, action, chord) + " can't be used because " + strings.TrimSuffix(why, ".") + "."
	}
	return ""
}

// Gives the action its keys and saves every key that differs from its default, saying what changed
func (b *bindings) set(action keys.Action, chords []string, told string) tea.Cmd {
	if err := b.kit.Env.Keys.Set(action.ID, chords); err != nil {
		return b.hub.Fail("That key can't be used. " + strs.Capital(strings.TrimSuffix(refusal(err), ".")) + ".")
	}
	b.list.Refresh()
	if b.refresh != nil {
		b.refresh()
	}
	return tea.Batch(b.save(), b.hub.Done(told))
}

// save keeps every key that differs from its default in the Shortcuts setting, and tells every card that the keys changed, so each
// message box binds its keys again
func (b *bindings) save() tea.Cmd {
	// Parked keys belong to actions with a screen that is gone, for example the widget from a plugin that is off. They stay saved until the
	// screen comes back
	changed := b.kit.Env.Keys.Parked()
	for _, action := range b.kit.Env.Keys.Actions() {
		if !b.kit.Env.Keys.AtDefault(action.ID) {
			changed[action.ID] = b.kit.Env.Keys.Keys(action.ID)
		}
	}
	return tea.Batch(rebound, tui.Async(func() func() tea.Cmd {
		ctx := b.kit.Env.Ctx
		// For an action with keys equal to the keys in use from the setting, the save writes back the raw setting text, so each ${NAME}
		// reference stays in the setting instead of the keys from its variable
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
				return b.kit.WM.Toast("Could not save your shortcuts: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
			}
			return nil
		}
	}))
}

// keptAsWritten returns the keys to save for every action that differs from its default. When the keys in use from the setting already
// equal the keys for an action, it returns the written setting text for that action and keeps every ${NAME} reference. Otherwise it
// returns the current keys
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
