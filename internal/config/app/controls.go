package app

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// picker returns the picker for the kind of thing in the setting value. It returns false when the setting has no thing kind or no screen
// has a picker for that kind. A table refers to things by its entry names, which its add row picks, so a table has no picker.
func (s *settings) picker(setting *configv1.Setting) (tui.Picker, bool) {
	if setting.GetKind() == configv1.Kind_KIND_TABLE {
		return tui.Picker{}, false
	}
	return s.kit.Picker(setting.GetPicks())
}

// beside returns the setting keys that its picker keeps beside the setting as one choice. A setting without a picker or with a
// single-value choice has no keys. A listed setting uses the keys from the last settings read, and any other setting asks the picker.
// Every caller shares the returned slice, so no caller may change it in place.
func (s *settings) beside(setting *configv1.Setting) []string {
	if keys, listed := s.besides[setting.GetKey()]; listed {
		return keys
	}
	return s.besideOf(setting)
}

// ask builds the picker request for the setting: the values for the setting and for the settings beside it.
func (s *settings) ask(setting *configv1.Setting) tui.Ask {
	values := map[string]string{}
	for _, each := range s.group(setting) {
		values[each.GetKey()] = each.GetValue()
	}
	_, of := tui.PickOf(setting.GetPicks())
	return tui.Ask{Title: setting.GetTitle(), Key: setting.GetKey(), Values: values, Profile: s.named, Of: of}
}

// choose opens the setting picker over the hub and saves every returned value as the row's own change. The job then finishes and closes
// the picker view, or the menu when the user came straight into it for this setting.
func (s *settings) choose(picker tui.Picker, setting *configv1.Setting) tea.Cmd {
	ask := s.ask(setting)
	// A single picked value ends the job after the save, however long the picker took to show its list. The returned values are saved for
	// the setting and the settings beside it, and the save skips any key outside that group
	ask.Done = func(values map[string]string) tea.Cmd {
		kept := map[string]string{}
		for _, each := range s.group(setting) {
			if value, ok := values[each.GetKey()]; ok {
				kept[each.GetKey()] = value
			}
		}
		if len(kept) == 0 {
			return nil
		}
		return s.keep(setting, kept, nil, true, "", nil)
	}
	// The picker registers its own list when it shows a list, so no caller waits for a list that never arrives. The empty value goes to the
	// setting and to each grouped setting that accepts an empty value, because together they are one choice
	if setting.GetEmpty() {
		ask.Empty = func() tea.Cmd {
			values := map[string]string{}
			for _, each := range s.group(setting) {
				if each.GetEmpty() {
					values[each.GetKey()] = "''"
				}
			}
			return ask.Done(values)
		}
	}
	return picker.Open(s.kit, s.hub, ask)
}

// empties lets the empty key store an Empty setting's empty value.
// It does so while the shown list has a value chosen.
func (s *settings) empties(setting *configv1.Setting, view wm.Card, empty func() tea.Cmd) {
	if s.hub != nil && setting.GetEmpty() && text(s.current(setting).GetValue()) != "" {
		s.hub.Empties(view, empty)
	}
}

// change changes the setting in the way that suits its kind: a value that refers to a thing opens the picker for that kind, a switch
// flips at once, a choice opens its choices, a list opens its items, a table opens its entries, a value that refers to a profile thing
// opens those things, and the rest open a text field, like a secret list or table. A setting that the administrator, Remote Config or a
// package manager controls fails with the reason.
func (s *settings) change(setting *configv1.Setting) tea.Cmd {
	// A choice registered for an earlier setting never carries over to this one
	if s.hub != nil {
		s.hub.Empties(nil, nil)
	}
	if setting.GetLocked() != "" {
		return s.fail(locked(setting))
	}
	// Each item in a list of things comes from the picker for the item kind
	if picker, ok := s.picker(setting); ok && setting.GetKind() != configv1.Kind_KIND_LIST {
		return s.choose(picker, setting)
	}
	// A secret list or table is typed again in full, like a text secret, because its value is never shown
	if kind := setting.GetKind(); setting.GetSecret() && (kind == configv1.Kind_KIND_LIST || kind == configv1.Kind_KIND_TABLE) {
		return s.push(s.field(setting))
	}
	switch setting.GetKind() {
	case configv1.Kind_KIND_TOGGLE:
		on, _ := decode(setting.GetValue()).(bool)
		flip := func() tea.Cmd { return s.save(setting, setting.GetKey(), strconv.FormatBool(!on), nil, "") }
		// A switch that needs consent asks on the current list or page before it turns on, and never before it turns off
		if consent := setting.GetConsent(); !on && consent != "" {
			var asker interface {
				Confirm(q cards.Question, yes func() tea.Cmd)
			}
			ok := false
			if s.hub != nil {
				asker, ok = s.hub.Top().(interface {
					Confirm(q cards.Question, yes func() tea.Cmd)
				})
			}
			if !ok {
				return s.fail(setting.GetTitle() + " was not turned on because it needs your consent first. Turn it on in /settings.")
			}
			asker.Confirm(cards.Question{Text: consent, Verb: "Enable"}, flip)
			return nil
		}
		return flip()
	case configv1.Kind_KIND_CHOICE:
		return s.pushPick(setting, s.choices(setting))
	case configv1.Kind_KIND_LIST:
		switch {
		case recorded(setting):
			var read parsed
			return s.push(s.records(setting.GetKey(), setting.GetTitle(), setting.GetDescription(), setting.GetEntry(), func() []any {
				held, _ := read.of(s.current(setting).GetValue()).([]any)
				return held
			}, func(next []any, from wm.Card, told string) tea.Cmd {
				encoded, err := encode(append([]any{}, next...))
				if err != nil {
					return s.fail(lang.Reason(err))
				}
				return s.save(setting, setting.GetKey(), encoded, from, told)
			}))
		case len(setting.GetOptions()) > 0:
			return s.push(s.checks(setting))
		}
		return s.push(s.items(setting))
	case configv1.Kind_KIND_TABLE:
		if single(setting) {
			return s.push(s.pairs(setting))
		}
		return s.push(s.entries(setting, ""))
	}
	if len(setting.GetNames()) > 0 {
		return s.pushPick(setting, s.things(setting))
	}
	return s.push(s.field(setting))
}

// pushPick shows the list that picks a setting's value. The empty key stores an Empty setting's empty value.
func (s *settings) pushPick(setting *configv1.Setting, list *cards.List) tea.Cmd {
	cmd := s.push(list)
	s.empties(setting, list, func() tea.Cmd { return s.save(setting, setting.GetKey(), "''", list, "") })
	return cmd
}

// push shows a view that changes a setting over the hub, or as a standalone dialog when there is no hub.
func (s *settings) push(view wm.Card) tea.Cmd {
	if s.hub == nil {
		hub, cmd := s.kit.Show(Edit, view)
		s.hub = hub
		return cmd
	}
	return s.hub.Push(view)
}

// current returns the setting from the last read, or the given setting when the last read does not have it.
func (s *settings) current(setting *configv1.Setting) *configv1.Setting {
	if now := s.find(setting.GetKey()); now != nil {
		return now
	}
	return setting
}

// choices lists the setting choices by title and marks the current choice.
func (s *settings) choices(setting *configv1.Setting) *cards.List {
	var read parsed
	held := func() string { return textOf(read.of(s.current(setting).GetValue())) }
	return s.pick(setting, setting.GetOptions(), held, func(option *configv1.Option) string { return strconv.Quote(option.GetValue()) })
}

// things lists the profile things for the setting value, each by title, plus the current value unchanged when no listed thing matches it.
func (s *settings) things(setting *configv1.Setting) *cards.List {
	var read parsed
	held := func() string { return textOf(read.of(s.current(setting).GetValue())) }
	options := slices.Clone(setting.GetNames())
	if now := held(); now != "" && !slices.ContainsFunc(options, func(option *configv1.Option) bool { return option.GetValue() == now }) {
		options = append(options, &configv1.Option{Value: now, Title: now})
	}
	return s.pick(setting, options, held, func(option *configv1.Option) string { return strconv.Quote(option.GetValue()) })
}

// pick lists a setting's options by title for the user to choose from, with the current option marked and selected. Enter saves the
// selected option, formatted by value, and finishes the job, and the reset key restores the default, which clears a setting with an empty
// default
func (s *settings) pick(setting *configv1.Setting, options []*configv1.Option, held func() string, value func(*configv1.Option) string) *cards.List {
	t := s.kit.Env.Theme
	said := func(option *configv1.Option) string {
		if option.GetTitle() != "" {
			return option.GetTitle()
		}
		return title(setting, option.GetValue())
	}
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   setting.GetTitle(),
		Glyph:   t.Glyphs.Settings,
		Key:     "setting:" + setting.GetKey(),
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{}, {Flex: 1, Rank: render.Stays}},
		Rows: func() [][]string {
			now := held()
			rows := make([][]string, len(options))
			for i, option := range options {
				rows[i] = []string{s.kit.Mark(true, option.GetValue() == now), said(option)}
			}
			return rows
		},
		Detail: func(i int) []string { return described(options, i) },
		Empty:  func() string { return "No options yet." },
		Hints: func(*cards.List, int) []wm.Hint {
			hints := []wm.Hint{{Action: "hub.use", Label: "choose"}}
			if s.yours(s.current(setting)) {
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "reset"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				return s.save(setting, setting.GetKey(), value(options[i]), list, "")
			},
			"hub.remove": func(*cards.List, int) tea.Cmd {
				if !s.yours(s.current(setting)) {
					return nil
				}
				return s.save(setting, setting.GetKey(), s.cleared(setting), list, "Reset "+setting.GetTitle()+".")
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	list.Select(slices.IndexFunc(options, func(option *configv1.Option) bool { return option.GetValue() == held() }))
	return list
}

// described returns the description for the option at i, for the pane beside an option list. It returns nil when the option has no
// description.
func described(options []*configv1.Option, i int) []string {
	if i < 0 || i >= len(options) || options[i].GetDescription() == "" {
		return nil
	}
	return []string{options[i].GetDescription()}
}

// checks lists the values that a list setting accepts. Each value turns on or off in place and saves at once.
func (s *settings) checks(setting *configv1.Setting) *cards.List {
	// The list value is parsed once per raw value and shared, so any change applies to a copy
	var read parsedList
	choices := optionChoices(setting)
	view := cards.NewItems(s.kit.Env, cards.ItemsSpec{
		Title:   setting.GetTitle(),
		Glyph:   s.kit.Env.Theme.Glyphs.Settings,
		Key:     "setting:" + setting.GetKey(),
		Ordered: setting.GetOrdered(),
		Choices: func() []cards.Choice { return choices },
		Held:    func() []string { return read.of(s.current(setting).GetValue()) },
		Words:   func(value string) string { return title(setting, value) },
		Store: func(items []string, change cards.ItemsChange, then func()) tea.Cmd {
			name := title(setting, change.Item)
			told := map[string]string{cards.ItemAdded: "Turned " + name + " on.", cards.ItemRemoved: "Turned " + name + " off.",
				cards.ItemMoved: name + " is now " + strs.Place(change.To+1) + "."}[change.Kind]
			return s.store(setting, items, told, then)
		},
	})
	s.views.Add(view)
	return view
}

// optionChoices returns a list setting's named values as its editor's choices, with titles and meanings.
func optionChoices(setting *configv1.Setting) []cards.Choice {
	var choices []cards.Choice
	for _, option := range setting.GetOptions() {
		choices = append(choices, cards.Choice{Value: option.GetValue(), Label: title(setting, option.GetValue()), Meaning: option.GetDescription()})
	}
	return choices
}

// item returns the label for one item in a text list: the item noun from the list, otherwise the list title.
func item(setting *configv1.Setting) string {
	if noun := setting.GetEntry().GetNoun(); noun != "" {
		return strs.Capital(noun)
	}
	return setting.GetTitle()
}

// items lists the items in a list setting. The user changes an item, removes it after a question, or adds a new item: the picker for its
// kind picks the item when the list refers to things, and otherwise the user types it under the item label. The last row adds an item and
// is selected while the list is empty. An ordered list moves the selected item up and down.
func (s *settings) items(setting *configv1.Setting) *cards.List {
	// The list value is parsed once per raw value and shared, so any change applies to a copy
	var read parsedList
	held := func() []string { return read.of(s.current(setting).GetValue()) }
	noun := setting.GetEntry().GetNoun()
	spec := cards.ItemsSpec{
		Title:   setting.GetTitle(),
		Glyph:   s.kit.Env.Theme.Glyphs.Settings,
		Key:     "setting:" + setting.GetKey(),
		Intro:   func() []string { return opening(setting.GetDescription()) },
		Adding:  adds(noun, setting.GetTitle()),
		Ordered: setting.GetOrdered(),
		Held:    held,
		Words:   func(item string) string { return s.itemWords(setting, item) },
		Store: func(items []string, change cards.ItemsChange, then func()) tea.Cmd {
			return s.store(setting, items, s.itemsTold(setting, change), then)
		},
		Ask: s.itemAsker(setting),
		// The help under the field explains the list purpose, then gives the example from the setting help
		Field: cards.Field{Label: item(setting), Help: strings.TrimSpace(setting.GetDescription() + "\n" + setting.GetHelp()), Path: pathOf(setting)},
	}
	if setting.GetOrdered() {
		spec.Detail = func(_ string, at, of int) []string {
			return []string{strs.Capital(strs.Place(at+1)) + " of " + strconv.Itoa(of) + "."}
		}
	}
	view := cards.NewItems(s.kit.Env, spec)
	s.views.Add(view)
	return view
}

// itemsTold returns the note that says one change to a list's items.
func (s *settings) itemsTold(setting *configv1.Setting, change cards.ItemsChange) string {
	said := s.itemWords(setting, change.Item)
	switch change.Kind {
	case cards.ItemAdded:
		return "Added " + said + "."
	case cards.ItemRemoved:
		return "Removed " + said + "."
	case cards.ItemChanged:
		return "Changed " + s.itemWords(setting, change.Was) + " to " + said + "."
	}
	return said + " is now " + strs.Place(change.To+1) + "."
}

// itemAsker returns the picker that picks one item for a list that names things.
// It returns nil when the list's items are typed.
func (s *settings) itemAsker(setting *configv1.Setting) func(heading, was string, done func(item string) tea.Cmd) tea.Cmd {
	picker, picks := s.picker(setting)
	if !picks {
		return nil
	}
	return func(heading, was string, done func(item string) tea.Cmd) tea.Cmd {
		asked := s.itemAsk(setting, was)
		asked.Title = heading
		asked.Done = func(values map[string]string) tea.Cmd { return done(text(values[setting.GetKey()])) }
		return picker.Open(s.kit, s.hub, asked)
	}
}

// itemAsk builds the picker request for one list item. The request has the item value, or no value for a new item.
func (s *settings) itemAsk(setting *configv1.Setting, item string) tui.Ask {
	_, of := tui.PickOf(setting.GetPicks())
	values := map[string]string{}
	if item != "" {
		if encoded, err := encode(item); err == nil {
			values[setting.GetKey()] = encoded
		}
	}
	return tui.Ask{Title: setting.GetTitle(), Key: setting.GetKey(), Values: values, Profile: s.named, Of: of, Item: true}
}

// itemWords describes a list item: the text from the picker for its kind, otherwise the setting's title for the item, otherwise the item
// unchanged.
func (s *settings) itemWords(setting *configv1.Setting, item string) string {
	if picker, ok := s.picker(setting); ok && picker.Shown != nil {
		if said := picker.Shown(s.itemAsk(setting, item)); said != "" {
			return said
		}
	}
	return title(setting, item)
}

// adds returns the label for the row and the job that add a list item: "Add a header" for a list with an item noun, otherwise "Add to"
// with the list title.
func adds(noun, title string) string {
	if noun != "" {
		return "Add " + article(noun) + " " + noun
	}
	return "Add to " + title
}

// adder returns the cell for a list's add row: its words, then the opens mark one blank after them. The kit's item lists draw their add
// row the same way.
func (s *settings) adder(words string) string {
	t := s.kit.Env.Theme
	return words + " " + render.Dim(t.Glyphs.Forward, t)
}

// opening returns the intro line over a list that can grow: its description, the same whether the list is empty or not, so the rows under
// it never move. A list without a description has no intro.
func opening(about string) []string {
	if about == "" {
		return nil
	}
	return []string{about}
}

// article returns the indefinite article for a noun, based on its first letter.
func article(noun string) string {
	if noun != "" && strings.ContainsRune("aeiou", rune(strings.ToLower(noun)[0])) {
		return "an"
	}
	return "a"
}

// store saves the items in a list setting with a note about the change, then runs then. A setting with named values keeps only the values
// it currently lists, so an item that disappeared after it was added, such as a provider removed from config.yaml, can't fail the save.
func (s *settings) store(setting *configv1.Setting, items []string, told string, then func()) tea.Cmd {
	if options := setting.GetOptions(); len(options) > 0 {
		items = slices.DeleteFunc(slices.Clone(items), func(item string) bool {
			return !slices.ContainsFunc(options, func(option *configv1.Option) bool { return option.GetValue() == item })
		})
	}
	value, err := encode(append([]string{}, items...))
	if err != nil {
		return s.fail(lang.Reason(err))
	}
	return s.keep(setting, map[string]string{setting.GetKey(): value}, nil, false, told, then)
}

// title returns the title for the choice or the thing with the value, or the value unchanged when no option has a title for it.
func title(setting *configv1.Setting, value string) string {
	for _, listed := range [][]*configv1.Option{setting.GetOptions(), setting.GetNames()} {
		for _, option := range listed {
			if option.GetValue() == value && option.GetTitle() != "" {
				return option.GetTitle()
			}
		}
	}
	return value
}

// inputOf returns the text a number's or a length's field opens with, and the tag after it.
// A share opens in percent and a size in its largest whole unit.
// A length's tag says what a bare number counts.
func inputOf(setting *configv1.Setting, value any) (text, tag string) {
	switch setting.GetKind() {
	case configv1.Kind_KIND_DURATION:
		text, _ = config.InputOf(value, "", lengthUnit(setting))
		return text, unitWords[setting.GetUnit()]
	case configv1.Kind_KIND_NUMBER:
		text, tag = config.InputOf(value, setting.GetCounts(), 0)
		if setting.GetCounts() == config.Plain {
			tag = ""
		}
		return text, tag
	}
	return textOf(value), ""
}

// typedOf returns the value a number's or a length's typed text stores, read in the field's tag.
// A length comes back as a count of the setting's unit.
func typedOf(setting *configv1.Setting, typed, tag string) (any, error) {
	// A setting whose zero means no limit stores that zero for each word for no limit and any number under 0, as the server reads them
	if setting.GetUnlimited() {
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "none", "null", "unlimited", "infinite", "infinity", "inf", "∞":
			return 0, nil
		}
		if value, err := typedOf(&configv1.Setting{Kind: setting.GetKind(), Unit: setting.GetUnit(), Counts: setting.GetCounts()}, typed,
			tag); err == nil {
			if n, ok := numeric(value); ok && n < 0 {
				return 0, nil
			}
			return value, nil
		}
	}
	if setting.GetKind() == configv1.Kind_KIND_DURATION {
		return config.Typed(typed, "", lengthUnit(setting), "")
	}
	return config.Typed(typed, setting.GetCounts(), 0, tag)
}

// lengthUnit returns the unit for a setting's stored length, or a second.
func lengthUnit(setting *configv1.Setting) time.Duration {
	return cmp.Or(unitLengths[setting.GetUnit()], time.Second)
}

// unitWords and unitLengths map each length unit name from the server to the words for what a bare number counts and to the unit length.
var (
	unitWords   = map[string]string{"ms": "milliseconds", "s": "seconds", "min": "minutes", "h": "hours", "days": "days"}
	unitLengths = map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "min": time.Minute, "h": time.Hour, "days": 24 * time.Hour}
)

// blank reports whether the setting is text or a choice with an empty default that an entry may leave out. An empty input for such a
// setting puts its default back, matching config.Setting.Blank.
func blank(setting *configv1.Setting) bool {
	if kind := setting.GetKind(); setting.GetNeed() || kind != configv1.Kind_KIND_TEXT && kind != configv1.Kind_KIND_CHOICE {
		return false
	}
	held, isText := decode(setting.GetDefaultValue()).(string)
	return isText && strings.TrimSpace(held) == ""
}

// check returns the reason that typed text is refused before it is sent, or an empty string when the text may be sent. An Empty or
// Nullable setting, a secret, a follower and text with an empty default accept an empty field. Any other setting needs a value, and the
// reset key puts back its default. A number is read in tag and refused outside the setting bounds.
func check(setting *configv1.Setting, typed, tag string) string {
	typed = strings.TrimSpace(typed)
	takes := setting.GetBounds()
	switch {
	case typed == "":
		if setting.GetEmpty() || setting.GetNullable() || setting.GetSecret() || setting.GetFrom() != "" || blank(setting) {
			return ""
		}
		return cmp.Or(takes, "required")
	case config.Referencing(typed):
		// A variable reference, such as ${MAX_TURNS}, is accepted for every setting kind because the variable value is read each time
		return ""
	}
	var number float64
	switch setting.GetKind() {
	case configv1.Kind_KIND_NUMBER, configv1.Kind_KIND_DURATION:
		value, err := typedOf(setting, typed, tag)
		n, ok := numeric(value)
		if err != nil || !ok {
			return cmp.Or(takes, typedWords(setting))
		}
		number = n
		// The zero of a setting whose zero means no limit is no limit, whatever its bounds
		if setting.GetUnlimited() && number == 0 {
			return ""
		}
	case configv1.Kind_KIND_TABLE:
		// A typed group is a JSON object, since only JSON separates its names from its values
		if _, ok := entryValue(typed).(map[string]any); !ok {
			return "a JSON object"
		}
		return ""
	default:
		if starts := setting.GetStarts(); len(starts) > 0 &&
			!slices.ContainsFunc(starts, func(start string) bool { return strings.HasPrefix(strings.ToLower(typed), strings.ToLower(start)) }) {
			return cmp.Or(takes, strs.Or(starts))
		}
		return ""
	}
	least, low := bound(setting.GetLeast())
	most, high := bound(setting.GetMost())
	// A number goes under 0 only when its setting allows it, through a least bound or a default under 0
	if (low && number < least) || (high && number > most) || number < 0 && !low && !under(setting.GetDefaultValue()) {
		return cmp.Or(takes, "0 or more")
	}
	return ""
}

// numeric returns a typed value's number. A variable reference gives false.
func numeric(value any) (float64, bool) {
	switch n := value.(type) {
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// typedWords returns the expected format that a number or length field shows when it refuses unreadable text.
func typedWords(setting *configv1.Setting) string {
	switch {
	case setting.GetKind() == configv1.Kind_KIND_DURATION:
		return "a length in s, m or h"
	case setting.GetCounts() == config.Share:
		return "a percent"
	case setting.GetCounts() == config.Bytes:
		return "a size in bytes, KiB, MiB or GiB"
	}
	return "a number"
}

// under reports whether a setting value is a number under 0.
func under(value string) bool {
	n, ok := numberOf(value)
	return ok && n < 0
}

// numberOf returns the number in a setting value, whole or with a point. It returns false when the value is not a number.
func numberOf(value string) (float64, bool) {
	switch n := decode(value).(type) {
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// bound parses a bound that the server sends as text. It returns false when the text is empty or not a number.
func bound(text string) (float64, bool) {
	if text == "" {
		return 0, false
	}
	n, err := strconv.ParseFloat(text, 64)
	return n, err == nil
}

// field builds the form where the user types a setting value: text, a number, a length of time or a secret, which may be a list or a
// table. The field starts with the value from the settings file, verbatim, with a variable reference kept as the reference, or with the
// default for a setting at its default. A value that follows another setting, and a value from any other source, starts with an empty
// field. The setting description and help show under the field and its unit after it, and an invalid value shows an error on its row. A
// number is typed as text, so a reference such as ${MAX_TURNS} can replace the number.
func (s *settings) field(setting *configv1.Setting) *cards.Form {
	var held any
	opened := false
	switch {
	case setting.GetSource() == configv1.Source_SOURCE_FILE:
		held = decode(setting.GetValue())
	case setting.GetSource() == configv1.Source_SOURCE_DEFAULT && setting.GetFrom() == "":
		// A setting at its own default opens with that value, selected, and saved unchanged writes nothing. A follower opens empty
		held, opened = decode(setting.GetDefaultValue()), true
	}
	value, tag := inputOf(setting, held)
	field := cards.Field{ID: "value", Label: setting.GetTitle(), Value: value, Help: strings.TrimSpace(setting.GetDescription() + "\n" + setting.GetHelp()),
		Unit: tag, Select: true, Check: func(typed string) string { return check(setting, typed, tag) }, Path: pathOf(setting)}
	if setting.GetSecret() {
		field.Kind, field.Value = cards.FieldSecret, ""
	}
	var form *cards.Form
	form = cards.NewForm(s.kit.Env, cards.FormSpec{
		Title:   setting.GetTitle(),
		Fields:  []cards.Field{field},
		Submit:  "Save",
		Context: fieldContext,
		Actions: map[string]func(*cards.Form) tea.Cmd{
			"settings.default": func(*cards.Form) tea.Cmd {
				return s.save(setting, setting.GetKey(), "null", form, "Reset "+setting.GetTitle()+".")
			},
		},
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			typed := strings.TrimSpace(values["value"])
			value := strconv.Quote(typed)
			switch {
			case opened && typed == strings.TrimSpace(field.Value):
				return s.hub.Finish(form)
			case typed == "" && (setting.GetSecret() || setting.GetFrom() != "" && !setting.GetEmpty() && !setting.GetNullable()):
				// An empty field keeps a secret unchanged and leaves a following value still following its source
				return s.hub.Finish(form)
			case typed == "":
				// An Empty setting stores its kind's zero, and a Nullable one stores null
				value = "''"
			case (setting.GetKind() == configv1.Kind_KIND_NUMBER || setting.GetKind() == configv1.Kind_KIND_DURATION) && !setting.GetSecret():
				// The number goes as its stored value, since the service never learns the field's unit.
				number, err := typedOf(setting, typed, tag)
				if err != nil {
					form.SetError("value", cmp.Or(setting.GetBounds(), typedWords(setting)))
					return nil
				}
				encoded, err := encode(number)
				if err != nil {
					return s.fail(lang.Reason(err))
				}
				value = encoded
			case setting.GetKind() == configv1.Kind_KIND_LIST:
				// The text goes verbatim, and the service splits it into items the same way that a list splits text from a file
			case setting.GetKind() == configv1.Kind_KIND_TABLE:
				encoded, err := encode(entryValue(typed))
				if err != nil {
					return s.fail(lang.Reason(err))
				}
				value = encoded
			}
			return s.save(setting, setting.GetKey(), value, form, "")
		},
	})
	s.typed = form
	return form
}

// save saves a YAML value under the key, which is the setting key or an entry key, and null puts the default back. The source view, when
// set, is the job, which finishes after the save.
func (s *settings) save(setting *configv1.Setting, key, value string, from wm.Card, told string) tea.Cmd {
	return s.keep(setting, map[string]string{key: value}, from, from != nil, told, nil)
}

// keep saves values written in YAML by key, for the setting, a setting beside it or one of its entries, and tells the app the settings'
// new values. A busy note shows while the values are saved. One toast reports the outcome: told when given, otherwise that the setting was
// saved, followed by when the change applies or what overrides it. A job that ends with the save finishes: its source view closes, or the
// menu the user came straight into for it. A refusal shows on the value's row in its source form. Then runs after the values are saved.
func (s *settings) keep(setting *configv1.Setting, values map[string]string, from wm.Card, ends bool, told string, then func()) tea.Cmd {
	hub, note := s.hub, 0
	if hub != nil && hub.Shown() {
		note = hub.Busy("Saving...")
	}
	keys := slices.Sorted(maps.Keys(values))
	// New values save before removals, so a moving thing is never lost on the way, and the setting's own value saves last
	slices.SortStableFunc(keys, func(a, b string) int {
		return cmp.Compare(order(setting, a, values[a]), order(setting, b, values[b]))
	})
	var reads []string
	for _, each := range s.group(setting) {
		reads = append(reads, each.GetKey())
	}
	// A field in a table entry changes the table too, so the table is read again after the field and is never older than its fields
	if table := setting.GetEntryOf(); table != "" {
		reads = append(reads, table)
	}
	return tui.Async(func() func() tea.Cmd {
		ctx := s.kit.Env.Ctx
		var err error
		for _, key := range keys {
			if _, err = s.service.Set(ctx, &configv1.SetRequest{Profile: s.named, Key: key, Value: values[key]}); err != nil {
				break
			}
		}
		var read []*configv1.Setting
		if err == nil {
			for _, key := range reads {
				response, failed := s.service.Get(ctx, &configv1.GetRequest{Profile: s.named, Key: key})
				if failed != nil {
					err = failed
					break
				}
				read = append(read, response.GetSetting())
			}
		}
		return func() tea.Cmd {
			s.writes++
			if note != 0 {
				hub.Over(note)
			}
			if err != nil {
				if form, ok := from.(*cards.Form); ok && form == s.typed && s.hub != nil && s.hub.Shown() {
					form.SetError("value", lang.Reason(err))
					return nil
				}
				return s.fail(lang.Reason(err))
			}
			for _, now := range read {
				if at, listed := s.where[now.GetKey()]; listed {
					s.all[at] = now
				}
			}
			// The row index follows the saved values, such as the count of changed settings in a section
			s.reindex()
			s.views.Refresh()
			if then != nil {
				then()
			}
			told = savedWords(read[0], told)
			var cmds []tea.Cmd
			// Screens follow the settings for the profile in use, so they hear about a change to another profile only when every profile
			// shares that setting
			for _, each := range read {
				if s.named == "" || s.global(each.GetSection()) {
					cmds = append(cmds, s.kit.Changed(each.GetKey(), each.GetValue()))
				}
			}
			// A change to a table of things reads every setting again, which includes the entry fields for an added or renamed thing. Any
			// other change reads the pages inside the areas again, because a change may add or rename a page
			if things(setting) {
				cmds = append(cmds, s.read(nil))
			} else if s.again != nil {
				cmds = append(cmds, s.again())
			}
			cmds = append(cmds, s.done(told))
			if s.hub == nil || !s.hub.Shown() {
				return tea.Batch(cmds...)
			}
			switch {
			case ends && from == nil:
				cmds = append(cmds, s.hub.Picked())
			case ends:
				cmds = append(cmds, s.hub.Finish(from))
			}
			return tea.Batch(cmds...)
		}
	})
}

// savedWords returns the one sentence that a toast says after a setting was saved: told when given, otherwise that the setting was saved,
// followed by what overrides the saved value, or otherwise by when the change applies.
func savedWords(now *configv1.Setting, told string) string {
	said := strings.TrimSuffix(cmp.Or(told, "Saved "+now.GetTitle()+"."), ".")
	switch now.GetSource() {
	case configv1.Source_SOURCE_ENVIRONMENT:
		return said + ", but the environment variable " + now.GetVariable() + " overrides it."
	case configv1.Source_SOURCE_MANAGED:
		return said + ", but your administrator's value overrides it."
	}
	switch now.GetApply() {
	case configv1.Apply_APPLY_NEXT_MESSAGE:
		return said + ", effective from your next message."
	case configv1.Apply_APPLY_NEW_SESSIONS:
		return said + ", effective in new sessions."
	case configv1.Apply_APPLY_RESTART:
		return said + ", effective after icebath restarts."
	}
	return said + "."
}

// order returns the position for a write in a batch: new values first, then removals, then the setting's own key.
func order(setting *configv1.Setting, key, value string) int {
	switch {
	case key == setting.GetKey():
		return 2
	case value == "null":
		return 1
	}
	return 0
}

// text returns a YAML value as text: a scalar written out, and an empty string for anything else.
func text(value string) string { return textOf(decode(value)) }

// textOf returns a decoded YAML value as text: a scalar written out, and an empty string for anything else.
func textOf(decoded any) string {
	switch decoded := decoded.(type) {
	case nil:
		return ""
	case string:
		return decoded
	case int, int64, float64, bool:
		return fmt.Sprint(decoded)
	}
	return ""
}

// Value as a list of text
func list(value string) []string {
	items, _ := decode(value).([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

// Value as one line of YAML
func encode(value any) (string, error) {
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return "", err
	}
	node.Style = yaml.FlowStyle
	out, err := yaml.Marshal(&node)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// pathOf returns the path kind for a setting's text, which tab completion uses in its field.
func pathOf(setting *configv1.Setting) cards.PathKind {
	switch setting.GetPath().GetKind() {
	case configv1.PathKind_PATH_KIND_FILE:
		return cards.PathFile
	case configv1.PathKind_PATH_KIND_FOLDER:
		return cards.PathFolder
	case configv1.PathKind_PATH_KIND_PROGRAM:
		return cards.PathProgram
	}
	return cards.PathNone
}
