// Keybinds every legend, palette and menu derives its keys from, bound per context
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

// Something a key may fire, handled by the manager, the app or the focused card depending on its context
type Action struct {
	ID      string
	Context string
	// Word shown beside the key in legends
	Label string
	// One line for the editor
	Doc     string
	Default []string
	// Fires while an overlay holds the input
	Overlay bool
	// Stays out of the palette, for editing and movement keys
	Quiet bool
	// Why the action may not take a chord of the map, empty when it may, such as a key the terminal keeps for itself or another action holds
	// where the action is pressed. Asked each time its keys are set, so the refusal is said where the key is recorded
	Refuse func(m *Map, chord string) string
	// Group is the leader sheet group that lists a Leader context key, shown as the group's name before its rows. The empty group is for
	// icebath's own keys, and the menu group, which the sheet lists last, is for the sheet's own controls.
	Group string
}

// Legend word of the action in the window's language, the registered word where the language has none
func (a Action) LabelText() string { return lang.Copy("key", a.ID, "label", a.Label) }

// One line description of the action in the window's language, the registered line where the language has none
func (a Action) DocText() string { return lang.Copy("key", a.ID, "doc", a.Doc) }

// Keybinds in force, with the registry they are drawn from
type Map struct {
	actions  []Action
	index    map[string]int
	binds    map[string][]string
	byChord  map[string]map[string]string
	contexts []string
	// Terminal reports ctrl and shift on a letter apart from ctrl alone, as the kitty keyboard protocol does
	shiftApart bool
	// Chords of actions taken out of the registry while they held keys of their own, given back should the action come again
	parked map[string][]string
	// Default keys the registry left out of an action, because another action of its context has them or no action may take them
	refused []Refusal
	// Count of the changes to the actions and their keys, which legends painted from the map are kept by
	version uint64
	// Legend of each action as last spelled, kept until an action or a key changes. Read from any goroutine through lang
	shown struct {
		sync.Mutex
		display map[string]string
	}
}

// Count of the changes to the actions and their keys so far, so a legend drawn from the map is drawn again only once it moved
func (m *Map) Version() uint64 { return m.version }

// Notes a change to the actions or their keys: the chord index is built again when next asked, and every legend spelled again
func (m *Map) changed() {
	m.byChord = nil
	m.version++
	m.shown.Lock()
	clear(m.shown.display)
	m.shown.Unlock()
}

// Sent to every card once a bind changed, so inputs rebuild the bindings they hold
type ChangedMsg struct{}

// Map holding every registered action at its default keys
func Default() *Map {
	m := &Map{index: map[string]int{}, binds: map[string][]string{}}
	for _, a := range registry {
		m.Register(a)
	}
	return m
}

// Adds a keymap context the file and the editor know, refusing a taken name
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

// Refusal is a key that an action did not get, and why: Holder is the action of its context that has the key, and is empty when no
// action may take the key there.
type Refusal struct {
	Action, Chord, Holder, Why string
}

// Refused returns the default keys that the registry left out of the actions registered so far, in the order they were refused.
func (m *Map) Refused() []Refusal { return slices.Clone(m.refused) }

// Button reports whether the chord is a key that only a window's buttons take: a number key. Enter, esc, y and n press a button through
// the action bound to them, and a number presses the button that shows it, so no action of a window's contexts takes a number.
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

// barred returns why no action of the context may take the chord, and empty text when one may. OS-reserved shortcuts are never bound,
// and a number key belongs to a window's buttons everywhere but after the leader.
func barred(context, chord string) string {
	if osReserved[chord] {
		return "that shortcut belongs to the operating system or terminal"
	}
	if context != Leader && Button(chord) {
		return "number keys press a window's buttons"
	}
	return ""
}

// Refuses returns why the action can't take the chord, as a clause that reads after "because", and empty text when it can. No action of
// a window's contexts takes a number key, and an action may refuse keys by a rule of its own (Action.Refuse). A key that another action
// has is not refused here: Holder names that action, so the key can be moved.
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

// defaulted returns the id of another action of the same context that has the chord among its default keys, and empty text when none has.
func (m *Map) defaulted(id, context, chord string) string {
	for _, other := range m.actions {
		if other.ID != id && other.Context == context && slices.Contains(other.Default, chord) {
			return other.ID
		}
	}
	return ""
}

// Register adds an action to the registry at its default keys, and replaces an action with the same id. A context never has one key on
// two actions: a default key that another action of the context has by default, or that no action may take, is taken out of the action's
// defaults, and a default key that another action has through a user's own bind is left unbound until that action releases it. Register
// returns the keys it left out.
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

// Puts the chords of an action in place under the lock a legend is spelled under, since legends are spelled from any goroutine through lang
func (m *Map) bind(id string, chords []string) {
	m.shown.Lock()
	m.binds[id] = chords
	m.shown.Unlock()
}

// Takes an action out of the registry, such as one of a screen that is gone, keeping the keys it held in place of its defaults for when
// it comes back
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

// Keys of the actions taken out of the registry that held keys of their own, by action
func (m *Map) Parked() map[string][]string {
	out := map[string][]string{}
	for id, chords := range m.parked {
		out[id] = slices.Clone(chords)
	}
	return out
}

// Every action in registry order
func (m *Map) Actions() []Action { return slices.Clone(m.actions) }

// Action with the id
func (m *Map) Action(id string) (Action, bool) {
	i, ok := m.index[id]
	if !ok {
		return Action{}, false
	}
	return m.actions[i], true
}

// Contexts in registry order
func (m *Map) Contexts() []string { return slices.Clone(m.contexts) }

// Chords bound to the action, none when it is unbound
func (m *Map) Keys(id string) []string { return slices.Clone(m.binds[id]) }

// First chord bound to the action, empty when it is unbound
func (m *Map) First(id string) string {
	if b := m.binds[id]; len(b) > 0 {
		return b[0]
	}
	return ""
}

// First chord of the action the terminal can send, formatted for a legend, empty when there is none. Spelled once until the keys change.
// Spelled under the lock the chords are put in place under, so a legend asked for from another goroutine reads them whole and is never
// kept from before a change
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

// Every chord of the action the terminal can send, formatted and space separated
func (m *Map) DisplayAll(id string) string {
	out := []string{}
	for _, c := range m.Sendable(id) {
		out = append(out, Format(c))
	}
	return strings.Join(out, " ")
}

// Records whether the terminal reports ctrl and shift on a letter apart from ctrl alone
func (m *Map) SetShiftApart(on bool) {
	if on != m.shiftApart {
		m.shown.Lock()
		m.shiftApart = on
		m.shown.Unlock()
		m.changed()
	}
}

// Whether the terminal reports modified keys apart, as the kitty keyboard protocol does
func (m *Map) ShiftApart() bool { return m.shiftApart }

// Why this terminal cannot send the chord, empty when it can: ctrl and shift on a letter and modified enter, tab or backspace need a
// terminal reporting modified keys apart, and command/super chords are never bound over OS shortcuts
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

// Chords of the action the terminal can send
func (m *Map) Sendable(id string) []string {
	var out []string
	for _, c := range m.binds[id] {
		if m.Unsendable(c) == "" {
			out = append(out, c)
		}
	}
	return out
}

// SetDefault changes the action's default keys. The action keeps the keys a user bound in their place, and takes the new keys only while
// it has its old defaults. A key that another action of the context has by default, or that no action may take, is left out of the new
// defaults, and a key that another action has through a user's own bind is left unbound. SetDefault reports the first key it left out.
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

// Id of another action in the same context holding the chord, empty when it is free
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

// Replaces every chord of the action with the given ones, refused when one is held by another action of its context or the action refuses it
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

// Binds the action to the one chord
func (m *Map) Rebind(id, chord string) error { return m.Set(id, []string{chord}) }

// Adds a chord to the action
func (m *Map) Add(id, chord string) error {
	return m.Set(id, append(m.Keys(id), chord))
}

// Leaves the action without keys
func (m *Map) Unbind(id string) error { return m.Set(id, nil) }

// Returns the action to its default keys
func (m *Map) Reset(id string) error {
	a, ok := m.Action(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	return m.Set(id, a.Default)
}

// Returns every action to its default keys
func (m *Map) defaults() {
	for _, a := range m.actions {
		m.bind(a.ID, slices.Clone(a.Default))
	}
	m.changed()
}

// Reports whether the action holds its default keys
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
			// A context has a key on one action only, which every way of binding keeps, so the first action to list a key has it
			if _, held := ctx[c]; !held {
				ctx[c] = a.ID
			}
		}
	}
}

// Actions bound to the key press by context, a shifted key no chord names looked up as the key alone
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
	// The contexts in their order and the global one after them, each once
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

// Actions of the contexts in registry order, the global ones last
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

// Spellings folded onto the modifiers, meta among them since terminals report the same key as either alt or meta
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

// Keypad codes folded onto the keys they stand for
var keypad = map[rune]rune{tea.KeyKpEnter: tea.KeyEnter, tea.KeyKpUp: tea.KeyUp, tea.KeyKpDown: tea.KeyDown, tea.KeyKpLeft: tea.KeyLeft, tea.KeyKpRight: tea.KeyRight, tea.KeyKpPgUp: tea.KeyPgUp, tea.KeyKpPgDown: tea.KeyPgDown, tea.KeyKpHome: tea.KeyHome, tea.KeyKpEnd: tea.KeyEnd, tea.KeyKpInsert: tea.KeyInsert, tea.KeyKpDelete: tea.KeyDelete, tea.KeyKpBegin: tea.KeyBegin, tea.KeyKpEqual: '=', tea.KeyKpMultiply: '*', tea.KeyKpPlus: '+', tea.KeyKpComma: ',', tea.KeyKpMinus: '-', tea.KeyKpDecimal: '.', tea.KeyKpDivide: '/', tea.KeyKp0: '0', tea.KeyKp1: '1', tea.KeyKp2: '2', tea.KeyKp3: '3', tea.KeyKp4: '4', tea.KeyKp5: '5', tea.KeyKp6: '6', tea.KeyKp7: '7', tea.KeyKp8: '8', tea.KeyKp9: '9'}

var specialNames = func() map[rune]string {
	out := map[rune]string{}
	for n, r := range special {
		out[r] = n
	}
	return out
}()

// Symbols the shift key produces on a US layout, so shift+= and + name the same chord
var shifted = map[rune]rune{'`': '~', '1': '!', '2': '@', '3': '#', '4': '$', '5': '%', '6': '^', '7': '&', '8': '*', '9': '(', '0': ')', '-': '_', '=': '+', '[': '{', ']': '}', '\\': '|', ';': ':', '\'': '"', ',': '<', '.': '>', '/': '?'}

// Modifier and key of a chord, the key a special name or one printable rune
type parts struct {
	mods tea.KeyMod
	name string
	r    rune
}

// Canonical chord, meta folded onto alt, letters lower case under shift and US symbols onto their shifted form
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

// Canonical form of a chord written by a person, such as Alt+Shift+L, G, ctrl+pgdn or alt++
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

// Every canonical chord a key press may stand for, the shifted symbol and the base layout key included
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

// Press of a named key such as backspace without its shift, false for a printable key or one without shift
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

// Chord a key press is stored as when captured, an Option typed character as its alt chord and the shifted symbol over the base key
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

// Key press a terminal reports for the chord, a shifted letter carrying its capital as text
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

// Chord as legends and the file spell it, a shifted letter as its capital, other keys by name and the command key as cmd on a Mac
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

// Two chords as a pair such as j/k, arrows in reading order, either alone when the other is unbound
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

// Puts every action back on its default keys
func (m *Map) ResetAll() {
	m.defaults()
}

// Canonical forms of chords written by a person, failing on the first that does not parse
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
