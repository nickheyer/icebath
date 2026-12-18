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

// picker returns the registered picker for setting, or false if none is registered or setting is a table (which uses entry pickers).
func (s *settings) picker(setting *configv1.Setting) (tui.Picker, bool) {
	if setting.GetKind() == configv1.Kind_KIND_TABLE {
		return tui.Picker{}, false
	}
	return s.kit.Picker(setting.GetPicks())
}

// beside returns sibling setting keys grouped with setting by its picker; callers must not mutate the returned slice.
func (s *settings) beside(setting *configv1.Setting) []string {
	if keys, listed := s.besides[setting.GetKey()]; listed {
		return keys
	}
	return s.besideOf(setting)
}

// ask constructs a picker request populated with the current values of setting and its grouped siblings.
func (s *settings) ask(setting *configv1.Setting) tui.Ask {
	values := map[string]string{}
	for _, each := range s.group(setting) {
		values[each.GetKey()] = each.GetValue()
	}
	_, of := tui.PickOf(setting.GetPicks())
	return tui.Ask{Title: setting.GetTitle(), Key: setting.GetKey(), Values: values, Profile: s.named, Of: of}
}

// choose opens the setting's registered picker and saves the selected values for setting and its grouped siblings.
func (s *settings) choose(picker tui.Picker, setting *configv1.Setting) tea.Cmd {
	ask := s.ask(setting)
	// Save returned values restricted to setting's picker group.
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
	// Clear all grouped settings that allow empty values together.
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

// empties registers the hub shortcut for clearing an Empty setting while a list view is open.
func (s *settings) empties(setting *configv1.Setting, view wm.Card, empty func() tea.Cmd) {
	if s.hub != nil && setting.GetEmpty() && text(s.current(setting).GetValue()) != "" {
		s.hub.Empties(view, empty)
	}
}

// change opens the editor or picker appropriate for setting's kind (or returns a lock error if locked).
func (s *settings) change(setting *configv1.Setting) tea.Cmd {
	// Clear any previous empty-shortcut binding before switching settings.
	if s.hub != nil {
		s.hub.Empties(nil, nil)
	}
	if setting.GetLocked() != "" {
		return s.fail(locked(setting))
	}
	// List settings use pickers per item rather than for the whole setting.
	if picker, ok := s.picker(setting); ok && setting.GetKind() != configv1.Kind_KIND_LIST {
		return s.choose(picker, setting)
	}
	// Secret lists and tables are re-entered as masked text forms so stored entries stay hidden.
	if kind := setting.GetKind(); setting.GetSecret() && (kind == configv1.Kind_KIND_LIST || kind == configv1.Kind_KIND_TABLE) {
		return s.push(s.field(setting))
	}
	switch setting.GetKind() {
	case configv1.Kind_KIND_TOGGLE:
		on, _ := decode(setting.GetValue()).(bool)
		flip := func() tea.Cmd { return s.save(setting, setting.GetKey(), strconv.FormatBool(!on), nil, "") }
		// Prompt for confirmation before turning on a setting that requires explicit Consent.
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
				return s.fail(setting.GetTitle() + " requires confirmation before enabling. Enable it in /settings.")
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
		case len(setting.GetOptions()) > 0 || len(setting.GetNames()) > 0:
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

// pushPick displays a choice or entity picker list and registers its clear-to-empty shortcut if applicable.
func (s *settings) pushPick(setting *configv1.Setting, list *cards.List) tea.Cmd {
	cmd := s.push(list)
	s.empties(setting, list, func() tea.Cmd { return s.save(setting, setting.GetKey(), "''", list, "") })
	return cmd
}

// push adds view to the active settings hub or opens it in a standalone dialog.
func (s *settings) push(view wm.Card) tea.Cmd {
	if s.hub == nil {
		hub, cmd := s.kit.Show(Edit, view)
		s.hub = hub
		return cmd
	}
	return s.hub.Push(view)
}

// current returns the latest loaded setting for setting.Key, or setting itself if absent.
func (s *settings) current(setting *configv1.Setting) *configv1.Setting {
	if now := s.find(setting.GetKey()); now != nil {
		return now
	}
	return setting
}

// choices builds a selection list for a Choice setting's options.
func (s *settings) choices(setting *configv1.Setting) *cards.List {
	var read parsed
	held := func() string { return textOf(read.of(s.current(setting).GetValue())) }
	return s.pick(setting, setting.GetOptions(), held, func(option *configv1.Option) string { return strconv.Quote(option.GetValue()) })
}

// things builds a selection list of named profile entities plus any custom current value.
func (s *settings) things(setting *configv1.Setting) *cards.List {
	var read parsed
	held := func() string { return textOf(read.of(s.current(setting).GetValue())) }
	options := slices.Clone(setting.GetNames())
	if now := held(); now != "" && !slices.ContainsFunc(options, func(option *configv1.Option) bool { return option.GetValue() == now }) {
		options = append(options, &configv1.Option{Value: now, Title: now})
	}
	return s.pick(setting, options, held, func(option *configv1.Option) string { return strconv.Quote(option.GetValue()) })
}

// pick builds an option-selection list view with checkmarks, option descriptions, and reset support.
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

// described returns the description for option i to show in the detail pane, or nil if unset.
func described(options []*configv1.Option, i int) []string {
	if i < 0 || i >= len(options) || options[i].GetDescription() == "" {
		return nil
	}
	return []string{options[i].GetDescription()}
}

// checks builds a multi-select checklist editor for a List setting with declared Options.
func (s *settings) checks(setting *configv1.Setting) *cards.List {
	// Parse once per stored string; mutating callers must copy the returned slice.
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

// optionChoices returns a list setting's declared options or known names as its editor's choices, with titles and meanings.
func optionChoices(setting *configv1.Setting) []cards.Choice {
	listed := setting.GetOptions()
	if len(listed) == 0 {
		listed = setting.GetNames()
	}
	var choices []cards.Choice
	for _, option := range listed {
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

// items builds the interactive item list view for free-form or picker-backed List settings.
func (s *settings) items(setting *configv1.Setting) *cards.List {
	// Parse once per stored string; mutating callers must copy the returned slice.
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

// itemsTold formats the status message for a list item addition, removal, edit, or reorder.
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

// itemAsker returns the picker callback for a picker-backed list item, or nil if items are typed directly.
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

// itemWords formats a list item via its picker, setting option title, or raw value.
func (s *settings) itemWords(setting *configv1.Setting, item string) string {
	if picker, ok := s.picker(setting); ok && picker.Shown != nil {
		if said := picker.Shown(s.itemAsk(setting, item)); said != "" {
			return said
		}
	}
	return title(setting, item)
}

// adds returns the add-row label ("Add a <noun>" or "Add to <title>").
func adds(noun, title string) string {
	if noun != "" {
		return "Add " + article(noun) + " " + noun
	}
	return "Add to " + title
}

// adder formats an add-row cell label with a trailing forward glyph.
func (s *settings) adder(words string) string {
	t := s.kit.Env.Theme
	return words + " " + render.Dim(t.Glyphs.Forward, t)
}

// opening returns the description block displayed above a list view, or nil if empty.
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

// store filters valid choices for optioned lists and persists the updated item slice.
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
		return text, unitWord(setting.GetUnit())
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
	// Coerce unlimited keywords and negative values to 0 on Unlimited settings.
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
	return cmp.Or(unitLength(setting.GetUnit()), time.Second)
}

// unitWord returns the words for what a bare number counts in the length unit the server names, or "" when the unit is unknown.
func unitWord(unit string) string {
	switch unit {
	case "ms":
		return "milliseconds"
	case "s":
		return "seconds"
	case "min":
		return "minutes"
	case "h":
		return "hours"
	case "days":
		return "days"
	}
	return ""
}

// unitLength returns the length of the unit the server names, or 0 when the unit is unknown.
func unitLength(unit string) time.Duration {
	switch unit {
	case "ms":
		return time.Millisecond
	case "s":
		return time.Second
	case "min":
		return time.Minute
	case "h":
		return time.Hour
	case "days":
		return 24 * time.Hour
	}
	return 0
}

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
		// Preserve ${NAME} variable references verbatim for all setting kinds.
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
		// Zero means unlimited regardless of numeric/duration bounds.
		if setting.GetUnlimited() && number == 0 {
			return ""
		}
	case configv1.Kind_KIND_TABLE:
		// Free-form table inputs require valid JSON objects to separate keys from values.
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
	// Allow negative numbers only when explicitly permitted by Least or a negative default.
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

// typedWords returns the expected input format hint shown when numeric or duration parsing fails.
func typedWords(setting *configv1.Setting) string {
	switch {
	case setting.GetKind() == configv1.Kind_KIND_DURATION:
		return "a duration in s, m, or h"
	case setting.GetCounts() == config.Share:
		return "a percent"
	case setting.GetCounts() == config.Bytes:
		return "a size in bytes, KiB, MiB, or GiB"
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

// field builds a text input form for scalars, durations, secrets, or masked collections.
// File-sourced values and own defaults pre-populate the input; followers and secrets start blank.
func (s *settings) field(setting *configv1.Setting) *cards.Form {
	var held any
	opened := false
	switch {
	case setting.GetSource() == configv1.Source_SOURCE_FILE:
		held = decode(setting.GetValue())
	case setting.GetSource() == configv1.Source_SOURCE_DEFAULT && setting.GetFrom() == "":
		// Pre-fill settings at their default so saving unchanged can skip writing.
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
				// Preserve existing secrets and non-Empty followers when submitted blank.
				return s.hub.Finish(form)
			case typed == "":
				// Store zero for Empty settings and null for Nullable settings.
				value = "''"
			case (setting.GetKind() == configv1.Kind_KIND_NUMBER || setting.GetKind() == configv1.Kind_KIND_DURATION) && !setting.GetSecret():
				// Convert entered number/duration into its stored unit before sending.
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
				// Send list input verbatim so the server splits items identically to config file parsing.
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

// save writes YAML value under key ("null" resets to default) and closes from when provided.
func (s *settings) save(setting *configv1.Setting, key, value string, from wm.Card, told string) tea.Cmd {
	return s.keep(setting, map[string]string{key: value}, from, from != nil, told, nil)
}

// keep writes YAML updates via ConfigService.Set, refreshes cached settings and views, emits Changed notifications,
// shows the outcome toast, and finishes or closes the originating view.
func (s *settings) keep(setting *configv1.Setting, values map[string]string, from wm.Card, ends bool, told string, then func()) tea.Cmd {
	hub, note := s.hub, 0
	if hub != nil && hub.Shown() {
		note = hub.Busy("Saving...")
	}
	keys := slices.Sorted(maps.Keys(values))
	// Write additions before removals, saving the primary setting key last.
	slices.SortStableFunc(keys, func(a, b string) int {
		return cmp.Compare(order(setting, a, values[a]), order(setting, b, values[b]))
	})
	var reads []string
	for _, each := range s.group(setting) {
		reads = append(reads, each.GetKey())
	}
	// Reload the enclosing table whenever one of its entry fields is modified.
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
			// Refresh precomputed UI index after updating settings state.
			s.reindex()
			s.views.Refresh()
			if then != nil {
				then()
			}
			told = savedWords(read[0], told)
			var cmds []tea.Cmd
			// Broadcast global changes regardless of profile, or profile changes only for the active profile.
			for _, each := range read {
				if s.named == "" || s.global(each.GetSection()) {
					cmds = append(cmds, s.kit.Changed(each.GetKey(), each.GetValue()))
				}
			}
			// Reload full settings when structured tables change so dynamic entry fields stay current; otherwise refresh area pages.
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

// savedWords formats the confirmation toast with override warnings or when the change takes effect.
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

// text returns decoded YAML text for a scalar value, or "".
func text(value string) string { return textOf(decode(value)) }

// textOf converts a decoded YAML scalar to a string, or "" for collections/nil.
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

// list decodes a YAML sequence as a slice of strings.
func list(value string) []string {
	items, _ := decode(value).([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

// encode serializes value as a single-line flow YAML string.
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

// pathOf maps a setting's Path.Kind to cards.PathKind for tab completion.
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
