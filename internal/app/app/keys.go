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

// The keyboard shortcuts, a page of General
type bindings struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	hub      *cards.Hub
	list     *cards.List
	rows     []keys.Action
	titles   map[string]string
	// Draws the page the shortcuts are over again, whose row counts the keys changed
	refresh func()
	// Cells of the rows as last made, the heading and the words a search reads of each, and the count of the changes to the keys, the count
	// of the changes to the words of the app and the style they were made at
	cells  [][]string
	groups []string
	words  []string
	made   struct {
		ok    bool
		keys  uint64
		words uint64
		look  theme.ID
	}
	// Detail of each row as made since the rows were, whether each was made, and whether they were made while what an action does showed
	// in its own column and while a search was typed
	details  [][]string
	detailed []bool
	shown    struct {
		ok             bool
		doc, searching bool
	}
}

// Where the keys of a context work, as a heading says it
func where(context string) string {
	return lang.Window().Capital(cmp.Or(lang.Copy("context", context, "about", keys.ContextDocs[context]), context))
}

// /keys: alone or with words to search, the keyboard shortcuts over the page of General; edit, export and import take the keymap as a file
// (keymap.go); reset, reload and option on or off are shortcuts that each say what they did in one line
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
		return kit.WM.Toast("/keys import takes the keymap file to read, such as one /keys export wrote.", wm.Warn, wm.DefaultToastTTL)
	case len(words) == 1 && words[0] == "reset":
		bound.ResetAll()
		return tea.Batch((&bindings{kit: kit, settings: settings}).save(), kit.WM.Toast("Every key is back to its default.", wm.Success, wm.DefaultToastTTL))
	case len(words) == 1 && words[0] == "reload":
		return tui.Async(func() func() tea.Cmd {
			// The keys are read as they are used, every ${NAME} among them the keys its variable names
			value, err := app.Used(kit.Env.Ctx, settings, appconfig.Keys, "")
			saved := map[string][]string{}
			if err == nil {
				err = yaml.Unmarshal([]byte(value), &saved)
			}
			return func() tea.Cmd {
				if err != nil {
					return kit.WM.Toast("Your keys could not be read. The error was: "+strings.TrimSuffix(tui.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
				}
				// As the app starts: every saved action lets go of its default keys first, so two that trade keys both take them; a saved key of
				// an action no screen has now waits for the screen that brings it; one the keys refuse leaves its action on its default keys,
				// and the rest are read all the same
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
				told := "Read your keys again. " + strs.Count(len(saved), "key") + " differ from their defaults."
				if len(refused) > 0 {
					return kit.WM.Toast(told+" Left on their defaults: "+strings.Join(refused, " "), wm.Warn, wm.DefaultToastTTL)
				}
				return kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL)
			}
		})
	case len(words) == 2 && words[0] == "option" && (words[1] == "on" || words[1] == "off"):
		return keep(kit, settings, appconfig.Option, strconv.FormatBool(words[1] == "on"))
	case len(words) > 0 && words[0] == "option":
		return kit.WM.Toast("/keys option takes on or off.", wm.Warn, wm.DefaultToastTTL)
	}
	return kit.Open(generalScreen, strings.TrimSpace(atKeys+" "+argument))
}

// Why a key can't be used, as a person reads it
func refusal(err error) string {
	return strings.TrimPrefix(err.Error(), "keys: ")
}

// Lists every shortcut over the hub, searched for the words, or on the action they name with nothing typed into the search
func (b *bindings) push(target string) tea.Cmd {
	bound := b.kit.Env.Keys
	b.table()
	t := b.kit.Env.Theme
	b.list = cards.NewList(b.kit.Env, cards.ListSpec{
		Title:   "Shortcuts",
		Glyph:   t.Glyphs.Keys,
		Key:     "keys",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Bar:     true,
		Search:  "Search keys",
		Intro: func() []string {
			return []string{"Every shortcut, under where it works. Enter records a new key for the one in hand."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
		Rows:    b.table,
		Group:   func(i int) string { return b.groups[i] },
		Words:   func(i int) string { return b.words[i] },
		Detail:  b.detail,
		Empty:   func() string { return "There are no keys to show." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(b.rows) {
				return nil
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.add", Label: "add a key"}}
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
					l.Confirm(cards.Question{Text: "Put back the default key of " + b.title(action) + "? " + b.defaults(action), Verb: "Reset"}, func() tea.Cmd {
						return b.set(action, action.Default, b.title(action)+" is back to its default key.")
					})
					return nil
				}
				if len(bound.Keys(action.ID)) == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Clear the keys of " + b.title(action) + "? It then has no key until you give it one.", Verb: "Clear"}, func() tea.Cmd {
					return b.set(action, nil, b.title(action)+" has no key now.")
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

// Cells of every shortcut, made again only once the keys, the words of the app or the style changed, else the very cells made before, which
// the list takes as rows that did not change. The actions are listed again then too, so those a screen added or took away meanwhile come
// and go
func (b *bindings) table() [][]string {
	bound, t := b.kit.Env.Keys, b.kit.Env.Theme
	if m := &b.made; m.ok && m.keys == bound.Version() && m.words == lang.Version() && m.look == t.ID() {
		return b.cells
	}
	b.made.ok, b.made.keys, b.made.words, b.made.look = true, bound.Version(), lang.Version(), t.ID()
	b.titles = map[string]string{}
	for _, command := range b.kit.WM.Commands() {
		if command.Title != "" {
			b.titles[command.ID] = command.TitleText()
		}
	}
	b.rows = arrange(bound.Actions())
	b.cells, b.groups, b.words = make([][]string, len(b.rows)), make([]string, len(b.rows)), make([]string, len(b.rows))
	for i, action := range b.rows {
		chords := bound.Sequences(action.ID)
		if chords == "" {
			chords = render.Dim("No key", t)
		} else if !bound.AtDefault(action.ID) {
			chords = render.Cool(chords, t)
		}
		b.cells[i] = []string{b.title(action), chords, render.Dim(action.DocText(), t)}
		b.groups[i] = where(action.Context)
		b.words[i] = b.groups[i] + " " + action.ID
	}
	b.details, b.detailed = make([][]string, len(b.rows)), make([]bool, len(b.rows))
	return b.cells
}

// Lines under the list about the shortcut of row i, each made once while the rows stay as they were made, what an action does shows or
// not in its own column and a search is typed or not
func (b *bindings) detail(i int) []string {
	if i < 0 || i >= len(b.rows) || i >= len(b.details) {
		return nil
	}
	doc, searching := !b.list.Shows(2), b.list.Query() != ""
	if s := &b.shown; !s.ok || s.doc != doc || s.searching != searching {
		s.ok, s.doc, s.searching = true, doc, searching
		clear(b.details)
		clear(b.detailed)
	}
	if !b.detailed[i] {
		b.details[i], b.detailed[i] = b.lines(b.rows[i], doc, searching), true
	}
	return b.details[i]
}

// Lines about the shortcut of an action: what it does when its column does not show it, where it works while a search leaves out the
// heading that says so, and its default once it was changed
func (b *bindings) lines(action keys.Action, doc, searching bool) []string {
	bound, t := b.kit.Env.Keys, b.kit.Env.Theme
	var lines []string
	if doc && action.DocText() != "" {
		lines = append(lines, strings.TrimSuffix(action.DocText(), ".")+".")
	}
	if searching {
		lines = append(lines, render.Dim("Works in: "+strings.ToLower(where(action.Context)), t))
	}
	if !bound.AtDefault(action.ID) {
		defaults := "no key"
		if len(action.Default) > 0 {
			shown := make([]string, len(action.Default))
			for i, chord := range action.Default {
				shown[i] = spelled(bound, action, chord)
			}
			defaults = strings.Join(shown, ", ")
		}
		lines = append(lines, render.Cool("You changed this. "+bound.Display("hub.remove")+" puts back the default, "+defaults+".", t))
	}
	return lines
}

// What the action runs on again once its default is back, as the second sentence of the question
func (b *bindings) defaults(action keys.Action) string {
	if len(action.Default) == 0 {
		return "It then has no key."
	}
	shown := make([]string, len(action.Default))
	for i, chord := range action.Default {
		shown[i] = spelled(b.kit.Env.Keys, action, chord)
	}
	return "It runs on " + strs.And(shown) + " again."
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
	// Each place by the order its first action was registered in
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
	return b.record(action, kept, "")
}

// Records a key for the action, a key it can't take refused right where it was pressed, before the prompt to press another
func (b *bindings) record(action keys.Action, kept []string, refused string) tea.Cmd {
	// A key after the leader is recorded alone, the leader's own key going before it
	press := "the new key for " + b.title(action)
	if lead := b.kit.Env.Keys.Display(keys.LeaderID); action.Context == keys.Leader && lead != "" {
		press = "the key that follows " + lead + " for " + b.title(action)
	}
	prompt := "Press " + press + ". " + strs.Capital(b.kit.Env.Keys.Display("capture.cancel")) + " cancels."
	if refused != "" {
		prompt = refused + " Press another key for " + b.title(action) + ", or " + b.kit.Env.Keys.Display("capture.cancel") + " to cancel."
	}
	b.list.Capture(prompt, func(chord string) tea.Cmd {
		if why := b.refuses(action, chord); why != "" {
			return b.record(action, kept, why)
		}
		pressed := spelled(b.kit.Env.Keys, action, chord)
		holder := b.kit.Env.Keys.Holder(action.ID, chord)
		if holder == "" {
			return b.set(action, append(slices.Clone(kept), chord), b.title(action)+" now runs on "+pressed+".")
		}
		other, _ := b.kit.Env.Keys.Action(holder)
		b.list.Confirm(cards.Question{Text: pressed + " runs " + b.title(other) + " now. Move it to " + b.title(action) + "?", Verb: "Move"}, func() tea.Cmd {
			rest := slices.DeleteFunc(b.kit.Env.Keys.Keys(holder), func(held string) bool { return held == chord })
			if err := b.kit.Env.Keys.Set(holder, rest); err != nil {
				return b.hub.Fail("The key could not be moved. " + strs.Capital(strings.TrimSuffix(refusal(err), ".")) + ".")
			}
			return b.set(action, append(slices.Clone(kept), chord), pressed+" now runs "+b.title(action)+" in place of "+b.title(other)+".")
		})
		return nil
	})
	return nil
}

// Why the action can't take the key, as a sentence, empty when it can
func (b *bindings) refuses(action keys.Action, chord string) string {
	if action.Refuse == nil {
		return ""
	}
	if why := action.Refuse(b.kit.Env.Keys, chord); why != "" {
		return spelled(b.kit.Env.Keys, action, chord) + " can't be used, because " + strings.TrimSuffix(why, ".") + "."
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

func (b *bindings) save() tea.Cmd {
	// The keys of an action whose screen is gone for now, such as the widget of a plugin turned off, stay saved for when it comes back
	changed := b.kit.Env.Keys.Parked()
	for _, action := range b.kit.Env.Keys.Actions() {
		if !b.kit.Env.Keys.AtDefault(action.ID) {
			changed[action.ID] = b.kit.Env.Keys.Keys(action.ID)
		}
	}
	return tui.Async(func() func() tea.Cmd {
		ctx := b.kit.Env.Ctx
		// The keys of an action that did not change go back as the setting writes them, so no ${NAME} among them is written as the keys
		// its variable names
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
				return b.kit.WM.Toast("Your keys could not be saved. The error was: "+strings.TrimSuffix(tui.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
			}
			return nil
		}
	})
}

// Keys of every action that differ from its default, to be saved: those of an action whose keys are what the setting already holds for use
// as the setting writes them, every ${NAME} kept, and the rest as they are now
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
