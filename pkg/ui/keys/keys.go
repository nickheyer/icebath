// Package keys defines the keybinds for each context. Every legend, palette and menu takes its keys from this package.
package keys

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Action is something a key can fire. The window manager, the app or the focused card handles it, depending on the action context.
type Action struct {
	ID      string
	Context string
	// Label is the word shown beside the key in legends
	Label string
	// Doc is the one-line description for the keybind editor
	Doc     string
	Default []string
	// Overlay reports whether the action fires while an overlay has the input focus
	Overlay bool
	// Quiet keeps the action out of the command palette. Editing and movement keys set it.
	Quiet bool
	// Refuse returns why the action cannot take a chord in the map, or an empty string when the action can take it. For example, the
	// terminal may keep the key for itself, or another action may have the key where the action fires. The map calls Refuse each time the
	// action keys are set, so the user sees the refusal where the key is recorded.
	Refuse func(m *Map, chord string) string
	// Group is the leader sheet group that lists a Leader context key. The sheet shows the group name above the group rows. The empty
	// group is for icebath's own keys, and the menu group, which the sheet lists last, is for the sheet's own controls.
	Group string
}

// LabelText returns the action legend word in the window language, or the registered word when the language has no translation
func (a Action) LabelText() string { return lang.Copy("key", a.ID, "label", a.Label) }

// DocText returns the one-line action description in the window language, or the registered line when the language has no translation
func (a Action) DocText() string { return lang.Copy("key", a.ID, "doc", a.Doc) }

// Map contains the active keybinds and the action registry behind them
type Map struct {
	actions  []Action
	index    map[string]int
	binds    map[string][]string
	byChord  map[string]map[string]string
	contexts []string
	// shiftApart reports whether the terminal distinguishes ctrl+shift on a letter from plain ctrl, like the kitty keyboard protocol
	shiftApart bool
	// vi reports whether every message box that binds the map takes vi keys
	vi bool
	// parked keeps the custom chords for each removed action. Register restores them when the action returns.
	parked map[string][]string
	// refused lists the default keys that the registry left out of an action, because another action in the same context has them or no
	// action can take them
	refused []Refusal
	// version counts the changes to the actions and their keys. Legends drawn from the map compare it to decide when to redraw.
	version uint64
	// shown caches the legend text for each action until an action or a key changes. Display reads the cache from any goroutine through
	// lang, so a mutex guards it.
	shown struct {
		sync.Mutex
		display map[string]string
	}
}

// Version returns the number of changes to the actions and their keys so far. A legend drawn from the map redraws only after the version
// changes.
func (m *Map) Version() uint64 { return m.version }

// changed records a change to the actions or their keys. It drops the chord index, which the next lookup rebuilds, and clears the cached
// legends.
func (m *Map) changed() {
	m.byChord = nil
	m.version++
	m.shown.Lock()
	clear(m.shown.display)
	m.shown.Unlock()
}

// ChangedMsg goes to every card after a bind changes, so inputs rebuild their bindings
type ChangedMsg struct{}

// Default returns a map with every action in the registry at its default keys
func Default() *Map {
	m := &Map{index: map[string]int{}, binds: map[string][]string{}}
	for _, a := range registry {
		m.Register(a)
	}
	return m
}

// AddContext adds a keymap context with a description for the keymap file and the keybind editor. It returns an error when the name or the
// description is empty or the name is already registered.
func AddContext(name, doc string) error {
	if name == "" || doc == "" {
		return errors.New("keys: a context needs a name and a description")
	}
	if ContextDocs[name] != "" {
		return fmt.Errorf("keys: context %s is already registered", name)
	}
	ContextDocs[name] = doc
	return nil
}

// Refusal is a key that an action did not get, and the reason. Holder is the action in the same context that has the key, and is empty
// when no action can take the key there.
type Refusal struct {
	Action, Chord, Holder, Why string
}

// Refused returns the default keys that the registry left out of the actions registered so far, in the order they were refused.
func (m *Map) Refused() []Refusal { return slices.Clone(m.refused) }

// Button reports whether the chord is a key that only a window's buttons take: a number key. Enter, esc, y and n press a button through
// the action bound to them, and a number presses the button that shows that number, so no action in a window context takes a number key.
func Button(chord string) bool {
	p, err := parse(chord)
	return err == nil && p.mods == 0 && p.name == "" && p.r >= '0' && p.r <= '9'
}

// osReserved holds shortcuts owned by the operating system or terminal emulator that icebath never overrides.
var osReserved = map[string]bool{
	"super+c": true, "super+v": true, "super+x": true, "super+q": true,
	"super+w": true, "super+t": true, "super+n": true, "super+h": true,
	"super+m": true, "super+tab": true,
	"alt+f4": true, "alt+tab": true,
	"ctrl+shift+c": true, "ctrl+shift+v": true,
}

// barred returns why no action in the context can take the chord, or an empty string when an action can take it. OS-reserved shortcuts
// are never bound, and a number key belongs to the window buttons everywhere except after the leader.
func barred(context, chord string) string {
	if osReserved[chord] {
		return "that shortcut belongs to the operating system or terminal"
	}
	if context != Leader && Button(chord) {
		return "number keys press a window's buttons"
	}
	return ""
}

// Refuses returns why the action cannot take the chord, as a clause that reads after "because", or an empty string when the action can
// take it. No action in a window context takes a number key, and an action can refuse keys with its own rule (Action.Refuse). Refuses
// does not refuse a key that another action has: Holder returns that action, so the key can move.
func (m *Map) Refuses(id, chord string) string {
	a, ok := m.Action(id)
	if !ok {
		return ""
	}
	c, err := Parse(chord)
	if err != nil {
		return ""
	}
	if why := barred(a.Context, c); why != "" {
		return why
	}
	if a.Refuse != nil {
		return a.Refuse(m, c)
	}
	return ""
}

// defaulted returns the id for another action in the same context that has the chord among its default keys, or an empty string when no
// such action exists.
func (m *Map) defaulted(id, context, chord string) string {
	for _, other := range m.actions {
		if other.ID != id && other.Context == context && slices.Contains(other.Default, chord) {
			return other.ID
		}
	}
	return ""
}

// Register adds an action to the registry at its default keys, and replaces an action with the same id. A context never has one key on
// two actions: Register drops a default key when another action in the context has that key by default or no action can take it. A
// default key that another action has through a custom user bind stays unbound until that action releases it. An action that Remove took
// out with custom keys gets those keys back. Register returns the keys it left out.
func (m *Map) Register(a Action) []Refusal {
	if a.Context == "" {
		a.Context = Global
	}
	if !slices.Contains(m.contexts, a.Context) {
		m.contexts = append(m.contexts, a.Context)
	}
	var left []Refusal
	chords := make([]string, 0, len(a.Default))
	for _, d := range a.Default {
		c, err := Parse(d)
		if err != nil {
			panic("keys: invalid default for " + a.ID + ": " + err.Error())
		}
		switch why := barred(a.Context, c); {
		case slices.Contains(chords, c):
		case why != "":
			left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
		case m.defaulted(a.ID, a.Context, c) != "":
			holder := m.defaulted(a.ID, a.Context, c)
			left = append(left, Refusal{Action: a.ID, Chord: c, Holder: holder, Why: Format(c) + " is bound to " + holder})
		default:
			chords = append(chords, c)
		}
	}
	a.Default = chords
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == a.ID })
	if i, ok := m.index[a.ID]; ok {
		m.actions[i] = a
	} else {
		m.index[a.ID] = len(m.actions)
		m.actions = append(m.actions, a)
	}
	bound := slices.Clone(chords)
	if held, ok := m.parked[a.ID]; ok {
		bound = held
		delete(m.parked, a.ID)
	}
	free := make([]string, 0, len(bound))
	for _, c := range bound {
		if why := barred(a.Context, c); why != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
			continue
		}
		if holder := m.Holder(a.ID, c); holder != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Holder: holder, Why: Format(c) + " is bound to " + holder})
			continue
		}
		free = append(free, c)
	}
	m.bind(a.ID, free)
	m.refused = append(m.refused, left...)
	m.changed()
	return left
}

// bind sets the chords for an action under the legend cache lock, because lang reads legends from any goroutine
func (m *Map) bind(id string, chords []string) {
	m.shown.Lock()
	m.binds[id] = chords
	m.shown.Unlock()
}

// Remove takes an action out of the registry, for example an action from a closed screen. When the action has custom keys, Remove keeps
// them so that Register restores them if the action returns.
func (m *Map) Remove(id string) {
	i, ok := m.index[id]
	if !ok {
		return
	}
	if !m.AtDefault(id) {
		if m.parked == nil {
			m.parked = map[string][]string{}
		}
		m.parked[id] = slices.Clone(m.binds[id])
	}
	m.actions = slices.Delete(m.actions, i, i+1)
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == id })
	m.shown.Lock()
	delete(m.binds, id)
	m.shown.Unlock()
	delete(m.index, id)
	for at := i; at < len(m.actions); at++ {
		m.index[m.actions[at].ID] = at
	}
	m.changed()
}

// Parked returns the custom keys for each removed action, by action id
func (m *Map) Parked() map[string][]string {
	out := map[string][]string{}
	for id, chords := range m.parked {
		out[id] = slices.Clone(chords)
	}
	return out
}

// Actions returns every action in registry order
func (m *Map) Actions() []Action { return slices.Clone(m.actions) }

// Action returns the action with the given id, and false when no action has that id
func (m *Map) Action(id string) (Action, bool) {
	i, ok := m.index[id]
	if !ok {
		return Action{}, false
	}
	return m.actions[i], true
}

// Contexts returns the contexts in registry order
func (m *Map) Contexts() []string { return slices.Clone(m.contexts) }

// Keys returns the chords bound to the action, or nil when the action is unbound
func (m *Map) Keys(id string) []string { return slices.Clone(m.binds[id]) }

// First returns the first chord bound to the action, or an empty string when the action is unbound
func (m *Map) First(id string) string {
	if b := m.binds[id]; len(b) > 0 {
		return b[0]
	}
	return ""
}

// Display returns the first action chord that the terminal can send, formatted for a legend, or an empty string when the terminal cannot
// send any chord for the action. Display caches the text until the keys change. It works under the same lock that bind uses, so a legend
// requested from another goroutine reads complete chords and never shows a stale key.
func (m *Map) Display(id string) string {
	m.shown.Lock()
	defer m.shown.Unlock()
	if text, known := m.shown.display[id]; known {
		return text
	}
	text := ""
	if c := m.Sendable(id); len(c) > 0 {
		text = Format(c[0])
	}
	if m.shown.display == nil {
		m.shown.display = map[string]string{}
	}
	m.shown.display[id] = text
	return text
}

// DisplayAll returns every action chord that the terminal can send, formatted and separated by spaces
func (m *Map) DisplayAll(id string) string {
	out := []string{}
	for _, c := range m.Sendable(id) {
		out = append(out, Format(c))
	}
	return strings.Join(out, " ")
}

// SetShiftApart records whether the terminal distinguishes ctrl+shift on a letter from plain ctrl
func (m *Map) SetShiftApart(on bool) {
	if on != m.shiftApart {
		m.shown.Lock()
		m.shiftApart = on
		m.shown.Unlock()
		m.changed()
	}
}

// ShiftApart reports whether the terminal distinguishes modified keys, like the kitty keyboard protocol
func (m *Map) ShiftApart() bool { return m.shiftApart }

// Vi reports whether vi keys are on in every message box that binds the map
func (m *Map) Vi() bool { return m.vi }

// SetVi turns vi keys on or off in every message box that binds the map. A change counts as a change to the keys, so every box rebinds.
func (m *Map) SetVi(on bool) {
	if on != m.vi {
		m.vi = on
		m.changed()
	}
}

// Unsendable returns why this terminal cannot send the chord, or an empty string when it can. ctrl+shift on a letter, enter or backspace
// with ctrl or shift, and ctrl+tab need a terminal that distinguishes modified keys, and return "kitty" otherwise. A super chord, the
// command key on a Mac, always returns "cmd" because the terminal emulator and the OS keep those shortcuts.
func (m *Map) Unsendable(chord string) string {
	p, err := parse(chord)
	if err != nil {
		return ""
	}
	switch {
	case p.mods&tea.ModSuper != 0:
		return "cmd"
	case m.shiftApart:
		return ""
	case p.name == "" && unicode.IsLetter(p.r) && p.mods&(tea.ModCtrl|tea.ModShift) == tea.ModCtrl|tea.ModShift:
		return "kitty"
	case (p.name == "enter" || p.name == "backspace") && p.mods&(tea.ModCtrl|tea.ModShift) != 0, p.name == "tab" && p.mods&tea.ModCtrl != 0:
		return "kitty"
	}
	return ""
}

// Sendable returns the action chords that the terminal can send
func (m *Map) Sendable(id string) []string {
	var out []string
	for _, c := range m.binds[id] {
		if m.Unsendable(c) == "" {
			out = append(out, c)
		}
	}
	return out
}

// SetDefault changes the action default keys. When the user bound custom keys for the action, the action keeps them, and it takes the new
// keys only while it still has its old defaults. SetDefault leaves a key out of the new defaults when another action in the context has
// that key by default or no action can take it. A key that another action has through a custom user bind stays unbound. SetDefault
// returns an error for the first key it left out.
func (m *Map) SetDefault(id string, chords []string) error {
	a, ok := m.Action(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	parsed, err := parseAll(chords)
	if err != nil {
		return err
	}
	var taken error
	refuse := func(c, why string) {
		if taken == nil {
			taken = fmt.Errorf("keys: %s", why)
		}
	}
	next := make([]string, 0, len(parsed))
	for _, c := range parsed {
		switch why := barred(a.Context, c); {
		case slices.Contains(next, c):
		case why != "":
			refuse(c, why)
		case m.defaulted(id, a.Context, c) != "":
			refuse(c, Format(c)+" is bound to "+m.defaulted(id, a.Context, c))
		default:
			next = append(next, c)
		}
	}
	following := slices.Equal(m.binds[id], a.Default)
	a.Default = next
	m.actions[m.index[id]] = a
	if !following {
		m.changed()
		return taken
	}
	var free []string
	for _, c := range next {
		if h := m.Holder(id, c); h != "" {
			refuse(c, Format(c)+" is bound to "+h)
			continue
		}
		free = append(free, c)
	}
	m.bind(id, free)
	m.changed()
	return taken
}

// Holder returns the id for another action in the same context that has the chord bound, or an empty string when the chord is free
func (m *Map) Holder(id, chord string) string {
	a, ok := m.Action(id)
	if !ok {
		return ""
	}
	for _, other := range m.actions {
		if other.ID != id && other.Context == a.Context && slices.Contains(m.binds[other.ID], chord) {
			return other.ID
		}
	}
	return ""
}

// Set replaces the action chords with chords. It returns an error and changes nothing when a chord does not parse, belongs to the
// operating system or a window button, is bound to another action in the same context, or fails the action Refuse rule.
func (m *Map) Set(id string, chords []string) error {
	a, ok := m.Action(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	out := make([]string, 0, len(chords))
	for _, raw := range chords {
		c, err := Parse(raw)
		if err != nil {
			return err
		}
		if why := barred(a.Context, c); why != "" {
			return errors.New(why)
		}
		if h := m.Holder(id, c); h != "" {
			return fmt.Errorf("keys: %s is bound to %s", Format(c), h)
		}
		if a.Refuse != nil {
			if why := a.Refuse(m, c); why != "" {
				return errors.New(why)
			}
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	m.bind(id, out)
	m.changed()
	return nil
}

// Rebind binds the action to the single chord
func (m *Map) Rebind(id, chord string) error { return m.Set(id, []string{chord}) }

// Add adds the chord to the action keys
func (m *Map) Add(id, chord string) error {
	return m.Set(id, append(m.Keys(id), chord))
}

// Unbind removes every key from the action
func (m *Map) Unbind(id string) error { return m.Set(id, nil) }

// Reset returns the action to its default keys
func (m *Map) Reset(id string) error {
	a, ok := m.Action(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	return m.Set(id, a.Default)
}

// defaults returns every action to its default keys
func (m *Map) defaults() {
	for _, a := range m.actions {
		m.bind(a.ID, slices.Clone(a.Default))
	}
	m.changed()
}

// AtDefault reports whether the action has its default keys
func (m *Map) AtDefault(id string) bool {
	a, ok := m.Action(id)
	return ok && slices.Equal(m.binds[id], a.Default)
}

func (m *Map) rebuild() {
	m.byChord = map[string]map[string]string{}
	for _, a := range m.actions {
		ctx := m.byChord[a.Context]
		if ctx == nil {
			ctx = map[string]string{}
			m.byChord[a.Context] = ctx
		}
		for _, c := range m.binds[a.ID] {
			// Every binding path keeps each key on one action per context, so the first action that lists a key gets it
			if _, held := ctx[c]; !held {
				ctx[c] = a.ID
			}
		}
	}
}

// Lookup returns the actions bound to the key press in the given contexts. When no action matches a shifted named key, Lookup tries the
// key without shift.
func (m *Map) Lookup(contexts []string, msg tea.KeyPressMsg) []string {
	out := m.lookup(contexts, Chords(msg))
	if len(out) == 0 {
		if plain, ok := Unshifted(msg); ok {
			out = m.lookup(contexts, Chords(plain))
		}
	}
	return out
}

func (m *Map) lookup(contexts []string, chords []string) []string {
	if m.byChord == nil {
		m.rebuild()
	}
	if len(chords) == 0 {
		return nil
	}
	var out []string
	// The loop visits the contexts in order, then the global context, and skips a repeated context
	for i := 0; i <= len(contexts); i++ {
		ctx := Global
		if i < len(contexts) {
			ctx = contexts[i]
		}
		if slices.Contains(contexts[:i], ctx) {
			continue
		}
		for _, c := range chords {
			if id, held := m.byChord[ctx][c]; held && !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out
}

// InContexts returns the actions for each given context in turn, each in registry order, and then the global actions
func (m *Map) InContexts(contexts []string) []Action {
	var out []Action
	for _, ctx := range append(slices.Clone(contexts), Global) {
		for _, a := range m.actions {
			if a.Context == ctx {
				out = append(out, a)
			}
		}
	}
	return out
}

var modOrder = []string{"ctrl", "alt", "shift", "super", "hyper"}

var modBits = map[string]tea.KeyMod{"ctrl": tea.ModCtrl, "alt": tea.ModAlt, "shift": tea.ModShift, "super": tea.ModSuper, "hyper": tea.ModHyper}

// modAliases maps other modifier spellings to the canonical modifiers. meta maps to alt because terminals report the same key as either
// alt or meta.
var modAliases = map[string]string{"control": "ctrl", "c": "ctrl", "option": "alt", "opt": "alt", "a": "alt", "s": "shift", "cmd": "super", "win": "super", "logo": "super", "mod": "alt", "meta": "alt", "m": "alt"}

var special = map[string]rune{
	"enter": tea.KeyEnter, "tab": tea.KeyTab, "backspace": tea.KeyBackspace, "esc": tea.KeyEscape, "space": tea.KeySpace,
	"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight, "insert": tea.KeyInsert, "delete": tea.KeyDelete,
	"pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown, "home": tea.KeyHome, "end": tea.KeyEnd, "begin": tea.KeyBegin, "find": tea.KeyFind, "select": tea.KeySelect,
	"menu": tea.KeyMenu, "pause": tea.KeyPause, "printscreen": tea.KeyPrintScreen,
	"f1": tea.KeyF1, "f2": tea.KeyF2, "f3": tea.KeyF3, "f4": tea.KeyF4, "f5": tea.KeyF5, "f6": tea.KeyF6, "f7": tea.KeyF7, "f8": tea.KeyF8, "f9": tea.KeyF9, "f10": tea.KeyF10, "f11": tea.KeyF11, "f12": tea.KeyF12,
	"f13": tea.KeyF13, "f14": tea.KeyF14, "f15": tea.KeyF15, "f16": tea.KeyF16, "f17": tea.KeyF17, "f18": tea.KeyF18, "f19": tea.KeyF19, "f20": tea.KeyF20, "f21": tea.KeyF21, "f22": tea.KeyF22, "f23": tea.KeyF23, "f24": tea.KeyF24,
}

var keyAliases = map[string]string{"escape": "esc", "return": "enter", "pgdn": "pgdown", "pagedown": "pgdown", "pageup": "pgup", "del": "delete", "ins": "insert", "bs": "backspace", "spc": "space", "plus": "+", "minus": "-", "comma": ",", "period": ".", "slash": "/", "backslash": "\\", "equal": "=", "equals": "="}

// keypad maps keypad codes to the matching main keys
var keypad = map[rune]rune{tea.KeyKpEnter: tea.KeyEnter, tea.KeyKpUp: tea.KeyUp, tea.KeyKpDown: tea.KeyDown, tea.KeyKpLeft: tea.KeyLeft, tea.KeyKpRight: tea.KeyRight, tea.KeyKpPgUp: tea.KeyPgUp, tea.KeyKpPgDown: tea.KeyPgDown, tea.KeyKpHome: tea.KeyHome, tea.KeyKpEnd: tea.KeyEnd, tea.KeyKpInsert: tea.KeyInsert, tea.KeyKpDelete: tea.KeyDelete, tea.KeyKpBegin: tea.KeyBegin, tea.KeyKpEqual: '=', tea.KeyKpMultiply: '*', tea.KeyKpPlus: '+', tea.KeyKpComma: ',', tea.KeyKpMinus: '-', tea.KeyKpDecimal: '.', tea.KeyKpDivide: '/', tea.KeyKp0: '0', tea.KeyKp1: '1', tea.KeyKp2: '2', tea.KeyKp3: '3', tea.KeyKp4: '4', tea.KeyKp5: '5', tea.KeyKp6: '6', tea.KeyKp7: '7', tea.KeyKp8: '8', tea.KeyKp9: '9'}

var specialNames = func() map[rune]string {
	out := map[rune]string{}
	for n, r := range special {
		out[r] = n
	}
	return out
}()

// shifted maps each key to the symbol that shift produces on a US layout, so shift+= and + are the same chord
var shifted = map[rune]rune{'`': '~', '1': '!', '2': '@', '3': '#', '4': '$', '5': '%', '6': '^', '7': '&', '8': '*', '9': '(', '0': ')', '-': '_', '=': '+', '[': '{', ']': '}', '\\': '|', ';': ':', '\'': '"', ',': '<', '.': '>', '/': '?'}

// parts is a parsed chord: its modifiers and its key, which is a special key name or one printable rune
type parts struct {
	mods tea.KeyMod
	name string
	r    rune
}

// canon returns the canonical chord. It folds meta onto alt, writes a capital letter as shift and the lowercase letter, and turns shift
// and a US symbol into the shifted symbol.
func canon(mods tea.KeyMod, name string, r rune) string {
	if mods&tea.ModMeta != 0 {
		mods = mods&^tea.ModMeta | tea.ModAlt
	}
	mods &= tea.ModCtrl | tea.ModAlt | tea.ModShift | tea.ModSuper | tea.ModHyper
	if name == "" {
		switch {
		case unicode.IsUpper(r):
			r = unicode.ToLower(r)
			mods |= tea.ModShift
		case mods&tea.ModShift != 0 && !unicode.IsLetter(r):
			if s, ok := shifted[r]; ok {
				r = s
				mods &^= tea.ModShift
			}
		}
	}
	var sb strings.Builder
	for _, m := range modOrder {
		if mods&modBits[m] != 0 {
			sb.WriteString(m)
			sb.WriteByte('+')
		}
	}
	if name != "" {
		sb.WriteString(name)
	} else {
		sb.WriteRune(r)
	}
	return sb.String()
}

// Parse returns the canonical form for a chord that the user wrote, such as Alt+Shift+L, G, ctrl+pgdn or alt++
func Parse(s string) (string, error) {
	p, err := parse(s)
	if err != nil {
		return "", err
	}
	return canon(p.mods, p.name, p.r), nil
}

func parse(s string) (parts, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return parts{}, fmt.Errorf("keys: empty chord")
	}
	var p parts
	key := ""
	body := raw
	switch {
	case body == "+":
		key = "+"
		body = ""
	case strings.HasSuffix(body, "++"):
		key = "+"
		body = strings.TrimSuffix(body, "++")
	}
	var fields []string
	if body != "" {
		fields = strings.Split(body, "+")
	}
	if key == "" {
		if len(fields) == 0 {
			return parts{}, fmt.Errorf("keys: %q is not a key", raw)
		}
		key = fields[len(fields)-1]
		fields = fields[:len(fields)-1]
	}
	for _, f := range fields {
		m := strings.ToLower(strings.TrimSpace(f))
		if a, ok := modAliases[m]; ok {
			m = a
		}
		bit, ok := modBits[m]
		if !ok {
			return parts{}, fmt.Errorf("keys: %q is not a modifier in %q", f, raw)
		}
		p.mods |= bit
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return parts{}, fmt.Errorf("keys: %q is not a key", raw)
	}
	if a, ok := keyAliases[strings.ToLower(key)]; ok {
		key = a
	}
	runes := []rune(key)
	if len(runes) == 1 {
		if !unicode.IsPrint(runes[0]) || runes[0] == ' ' {
			return parts{}, fmt.Errorf("keys: %q is not a printable key in %q", key, raw)
		}
		p.r = runes[0]
		return p, nil
	}
	name := strings.ToLower(key)
	if _, ok := special[name]; !ok {
		return parts{}, fmt.Errorf("keys: unknown key %q in %q", key, raw)
	}
	p.name = name
	return p, nil
}

// Chords returns every canonical chord that a key press can mean, including the shifted symbol and the base layout key
func Chords(msg tea.KeyPressMsg) []string {
	var out []string
	add := func(mods tea.KeyMod, code rune) {
		if k, ok := keypad[code]; ok {
			code = k
		}
		var c string
		if name, ok := specialNames[code]; ok {
			c = canon(mods, name, 0)
		} else if unicode.IsPrint(code) && code != ' ' {
			c = canon(mods, "", code)
		} else {
			return
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	mods := msg.Mod &^ (tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock)
	if msg.Code == tea.KeyExtended {
		return nil
	}
	add(mods, msg.Code)
	if msg.ShiftedCode != 0 {
		add(mods&^tea.ModShift, msg.ShiftedCode)
	}
	if text := []rune(msg.Text); len(text) == 1 && mods&^tea.ModShift == 0 {
		add(0, text[0])
	}
	if msg.BaseCode != 0 {
		add(mods, msg.BaseCode)
	}
	for _, c := range optionChords(msg) {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

// Unshifted returns a named key press, such as shift+backspace, with shift removed. It returns false when the key is printable or the
// press has no shift.
func Unshifted(msg tea.KeyPressMsg) (tea.KeyPressMsg, bool) {
	if msg.Mod&tea.ModShift == 0 {
		return msg, false
	}
	code := msg.Code
	if k, ok := keypad[code]; ok {
		code = k
	}
	if _, named := specialNames[code]; !named {
		return msg, false
	}
	msg.Code = code
	msg.Mod &^= tea.ModShift
	return msg, true
}

// IsModifier reports whether the key press is a standalone modifier or lock key with no character or action key.
func IsModifier(msg tea.KeyPressMsg) bool {
	switch msg.Code {
	case tea.KeyLeftShift, tea.KeyRightShift, tea.KeyLeftAlt, tea.KeyRightAlt, tea.KeyLeftCtrl, tea.KeyRightCtrl, tea.KeyLeftSuper, tea.KeyRightSuper, tea.KeyLeftMeta, tea.KeyRightMeta, tea.KeyLeftHyper, tea.KeyRightHyper, tea.KeyIsoLevel3Shift, tea.KeyIsoLevel5Shift, tea.KeyCapsLock, tea.KeyNumLock, tea.KeyScrollLock:
		return true
	}
	return false
}

// Captured returns the chord to store for a captured key press. A character typed with Option becomes its alt chord, and the shifted
// symbol wins over the base key. It returns false when the press is a lone modifier or has no chord.
func Captured(msg tea.KeyPressMsg) (string, bool) {
	if IsModifier(msg) {
		return "", false
	}
	chords := Chords(msg)
	if len(chords) == 0 {
		return "", false
	}
	if alt := optionChords(msg); len(alt) > 0 {
		return alt[0], true
	}
	return chords[0], true
}

// Press returns the key press that a terminal reports for the chord. A shifted letter has its capital letter as text.
func Press(chord string) tea.KeyPressMsg {
	p, err := parse(chord)
	if err != nil {
		return tea.KeyPressMsg{}
	}
	p, _ = parse(canon(p.mods, p.name, p.r))
	typed := p.mods&^tea.ModShift == 0
	if p.name != "" {
		k := tea.KeyPressMsg{Code: special[p.name], Mod: p.mods}
		if p.name == "space" && typed {
			k.Text = " "
		}
		return k
	}
	k := tea.KeyPressMsg{Code: p.r, Mod: p.mods}
	if typed {
		text := p.r
		if p.mods&tea.ModShift != 0 && unicode.IsLetter(p.r) {
			text = unicode.ToUpper(p.r)
			k.ShiftedCode = text
		}
		k.Text = string(text)
	}
	return k
}

// Format returns the chord text for legends and the keymap file. A shifted letter becomes its capital, other keys appear by name, and
// the super key appears as cmd on a Mac.
func Format(chord string) string {
	if chord == "" {
		return ""
	}
	p, err := parse(chord)
	if err != nil {
		return chord
	}
	if p.name == "" && unicode.IsLetter(p.r) && p.mods == tea.ModShift {
		return string(unicode.ToUpper(p.r))
	}
	if runtime.GOOS == "darwin" {
		return strings.Replace(canon(p.mods, p.name, p.r), "super+", "cmd+", 1)
	}
	return canon(p.mods, p.name, p.r)
}

// Pair returns two chords as a pair such as j/k, with arrows in reading order. When one chord is unbound, Pair returns only the other
// chord.
func Pair(a, b string) string {
	fa, fb := Format(a), Format(b)
	switch {
	case fa == "":
		return fb
	case fb == "":
		return fa
	case strings.TrimSuffix(fa, "down") == strings.TrimSuffix(fb, "up") && strings.HasSuffix(fa, "down"), strings.TrimSuffix(fa, "right") == strings.TrimSuffix(fb, "left") && strings.HasSuffix(fa, "right"):
		fa, fb = fb, fa
	}
	return fa + "/" + fb
}

// ResetAll returns every action to its default keys
func (m *Map) ResetAll() {
	m.defaults()
}

// parseAll returns the canonical forms for chords that the user wrote. It fails on the first chord that does not parse.
func parseAll(chords []string) ([]string, error) {
	out := make([]string, 0, len(chords))
	for _, c := range chords {
		p, err := Parse(c)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}
