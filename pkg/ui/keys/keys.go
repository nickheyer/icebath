// Package keys defines keybindings, contexts, and chord parsing for the TUI.
package keys

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Action represents a bindable command handled by the window manager, app, or focused card.
type Action struct {
	ID      string
	Context string
	// Label is the short name shown in key legends.
	Label string
	// Doc is the one-line description shown in the keybind editor.
	Doc     string
	Default []string
	// Overlay allows the action to fire while an overlay has focus.
	Overlay bool
	// Quiet excludes the action from the command palette.
	Quiet bool
	// Refuse optionally validates whether a chord can be bound to this action, returning an error reason or empty string.
	Refuse func(m *Map, chord string) string
	// Group sets the section heading in the leader sheet (empty for top-level, "menu" for sheet controls).
	Group string
}

// LabelText returns the localized legend label.
func (a Action) LabelText() string { return lang.Copy("key", a.ID, "label", a.Label) }

// DocText returns the localized one-line description.
func (a Action) DocText() string { return lang.Copy("key", a.ID, "doc", a.Doc) }

// Map stores active keybindings and the action registry.
type Map struct {
	mu       sync.RWMutex
	actions  []Action
	index    map[string]int
	binds    map[string][]string
	byChord  map[string]map[string]string
	contexts []string
	// shiftApart indicates whether the terminal distinguishes ctrl+shift+letter from ctrl+letter.
	shiftApart bool
	// vi enables vi keybindings in text composers.
	vi bool
	// parked preserves custom bindings for removed actions so re-registration restores them.
	parked map[string][]string
	// refused records default chords skipped due to conflicts or restrictions.
	refused []Refusal
	// version increments on registry or binding changes for legend cache invalidation.
	version uint64
	// shown publishes immutable formatted display strings for lock-free reads, nil after a change until a read builds them again
	shown atomic.Pointer[shownSet]
}

// shownSet holds immutable formatted display strings per action for lock-free reads.
type shownSet struct {
	display    map[string]string
	displayAll map[string]string
	sequence   map[string]string
	sequences  map[string]string
}

// contextMu guards concurrent reads and writes to contextDocs.
var contextMu sync.RWMutex

// ContextDoc returns the registered description for context name, or empty string if unregistered.
func ContextDoc(name string) string {
	contextMu.RLock()
	defer contextMu.RUnlock()
	return contextDocs()[name]
}

// Version returns the monotonic binding revision counter.
func (m *Map) Version() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.version
}

// changedLocked increments version and drops the chord lookups and the display snapshot, which the first read that needs them builds
// again. Registering hundreds of actions in a row therefore builds each once, not once per action. Callers must hold m.mu.Lock().
func (m *Map) changedLocked() {
	m.byChord = nil
	m.version++
	m.shown.Store(nil)
}

// displays returns the display snapshot for the current bindings, which the first read after a change builds under the read lock. A
// Refuse predicate runs while m.mu is locked and may ask this map for displays, so whatever calls one publishes the snapshot first
// through shownLocked, and the read here then never waits on m.mu.
func (m *Map) displays() *shownSet {
	if s := m.shown.Load(); s != nil {
		return s
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.shownLocked()
}

// shownLocked returns the display snapshot, building and publishing it when a change dropped it. A change stores nil while it holds
// the write lock, so a snapshot stored under either lock is never older than the bindings. Callers must hold m.mu.
func (m *Map) shownLocked() *shownSet {
	if s := m.shown.Load(); s != nil {
		return s
	}
	s := m.buildShownLocked()
	m.shown.Store(s)
	return s
}

// buildShownLocked builds an immutable formatted-chord snapshot from current bindings. Callers must hold m.mu.
func (m *Map) buildShownLocked() *shownSet {
	n := len(m.actions)
	s := &shownSet{
		display:    make(map[string]string, n),
		displayAll: make(map[string]string, n),
		sequence:   make(map[string]string, n),
		sequences:  make(map[string]string, n),
	}
	sendable := make(map[string][]string, n)
	for _, a := range m.actions {
		chords := m.sendableLocked(a.ID)
		sendable[a.ID] = chords
		if len(chords) > 0 {
			s.display[a.ID] = Format(chords[0])
			formatted := make([]string, len(chords))
			for i, c := range chords {
				formatted[i] = Format(c)
			}
			s.displayAll[a.ID] = strings.Join(formatted, " ")
		}
	}
	lead := s.display[LeaderID]
	for _, a := range m.actions {
		if a.Context != Leader {
			if d := s.display[a.ID]; d != "" {
				s.sequence[a.ID] = d
			}
			if all := s.displayAll[a.ID]; all != "" {
				s.sequences[a.ID] = all
			}
			continue
		}
		if lead == "" {
			continue
		}
		if a.ID == literalID {
			both := lead + " " + lead
			s.sequence[a.ID] = both
			s.sequences[a.ID] = both
			continue
		}
		if key := s.display[a.ID]; key != "" {
			s.sequence[a.ID] = lead + " " + key
		}
		if chords := sendable[a.ID]; len(chords) > 0 {
			parts := make([]string, len(chords))
			for i, c := range chords {
				parts[i] = lead + " " + Format(c)
			}
			s.sequences[a.ID] = strings.Join(parts, ", ")
		}
	}
	return s
}

// snapshotLocked returns a lightweight read-only view with an unlocked mutex for Refuse predicates while m.mu is held. It publishes
// m's own display snapshot too, so a predicate that asks m itself for displays finds them without waiting on m.mu. Every caller takes
// its first snapshot before it changes anything, so those displays are the ones from before the change.
func (m *Map) snapshotLocked() *Map {
	byChord := m.byChord
	if byChord == nil {
		byChord = m.buildChordMapLocked()
	}
	snap := &Map{
		actions:    m.actions,
		index:      m.index,
		binds:      m.binds,
		byChord:    byChord,
		contexts:   m.contexts,
		shiftApart: m.shiftApart,
		vi:         m.vi,
		version:    m.version,
	}
	snap.shown.Store(m.shownLocked())
	return snap
}

// ChangedMsg notifies cards to refresh keybindings after a map update.
type ChangedMsg struct{}

// Default returns a Map populated with all built-in actions at their default chords.
func Default() *Map {
	m := &Map{index: map[string]int{}, binds: map[string][]string{}}
	for _, a := range registry() {
		m.Register(a)
	}
	return m
}

// AddContext registers or updates a context name and description for keymap files and editors.
func AddContext(name, doc string) error {
	if name == "" || doc == "" {
		return errors.New("keys: context name and description are required")
	}
	contextMu.Lock()
	contextDocs()[name] = doc
	contextMu.Unlock()
	return nil
}

// Refusal describes a default chord skipped during registration, with Holder naming any conflicting action.
type Refusal struct {
	Action, Chord, Holder, Why string
}

// Refused returns default chords skipped during registration.
func (m *Map) Refused() []Refusal {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.refused)
}

// Button reports whether chord is a plain digit (0-9) reserved for dialog button selection.
func Button(chord string) bool {
	p, err := parse(chord)
	return err == nil && p.mods == 0 && p.name == "" && p.r >= '0' && p.r <= '9'
}

// osReserved reports whether chord is a shortcut owned by the OS or terminal emulator.
func osReserved(chord string) bool {
	switch chord {
	case "super+c", "super+v", "super+x", "super+q", "super+w", "super+t", "super+n", "super+h", "super+m", "super+tab", "alt+f4", "alt+tab",
		"ctrl+shift+c", "ctrl+shift+v":
		return true
	}
	return false
}

// barred reports why chord cannot be bound in context, or empty string if allowed.
func barred(context, chord string) string {
	if osReserved(chord) {
		return "reserved by the operating system or terminal"
	}
	if context != Leader && Button(chord) {
		return "number keys are reserved for dialog buttons"
	}
	return ""
}

// Refuses returns a reason why id cannot bind chord (for display after "because"), or empty string if allowed.
func (m *Map) Refuses(id, chord string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.actionLocked(id)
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
		return a.Refuse(m.snapshotLocked(), c)
	}
	return ""
}

// defaultedLocked returns another action ID in context that uses chord as a default, or empty string.
func (m *Map) defaultedLocked(id, context, chord string) string {
	for _, other := range m.actions {
		if other.ID != id && other.Context == context && slices.Contains(other.Default, chord) {
			return other.ID
		}
	}
	return ""
}

// Register adds or replaces an action, binding its valid defaults or parked custom bindings and returning skipped chords.
func (m *Map) Register(a Action) []Refusal {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.index == nil {
		m.index = map[string]int{}
	}
	if m.binds == nil {
		m.binds = map[string][]string{}
	}
	if a.Context == "" {
		a.Context = Global
	}
	if !slices.Contains(m.contexts, a.Context) {
		m.contexts = append(m.contexts, a.Context)
	}
	var snap *Map
	if a.Refuse != nil {
		snap = m.snapshotLocked()
	}
	var left []Refusal
	chords := make([]string, 0, len(a.Default))
	for _, d := range a.Default {
		c, err := Parse(d)
		if err != nil {
			panic("keys: invalid default for " + a.ID + ": " + err.Error())
		}
		if slices.Contains(chords, c) {
			continue
		}
		if why := barred(a.Context, c); why != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
			continue
		}
		if holder := m.defaultedLocked(a.ID, a.Context, c); holder != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Holder: holder, Why: Format(c) + " is bound to " + holder})
			continue
		}
		if a.Refuse != nil {
			if why := a.Refuse(snap, c); why != "" {
				left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
				continue
			}
		}
		chords = append(chords, c)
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
	if a.Refuse != nil {
		snap = m.snapshotLocked()
	}
	free := make([]string, 0, len(bound))
	for _, c := range bound {
		if why := barred(a.Context, c); why != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
			continue
		}
		if holder := m.holderLocked(a.ID, c); holder != "" {
			left = append(left, Refusal{Action: a.ID, Chord: c, Holder: holder, Why: Format(c) + " is bound to " + holder})
			continue
		}
		if a.Refuse != nil {
			if why := a.Refuse(snap, c); why != "" {
				left = append(left, Refusal{Action: a.ID, Chord: c, Why: why})
				continue
			}
		}
		free = append(free, c)
	}
	m.binds[a.ID] = free
	m.refused = append(m.refused, left...)
	m.changedLocked()
	return left
}

// Remove unregisters an action, parking any custom bindings for future restoration.
func (m *Map) Remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.index[id]
	if !ok {
		return
	}
	if !m.atDefaultLocked(id) {
		if m.parked == nil {
			m.parked = map[string][]string{}
		}
		m.parked[id] = slices.Clone(m.binds[id])
	}
	m.actions = slices.Delete(m.actions, i, i+1)
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == id })
	delete(m.binds, id)
	delete(m.index, id)
	for at := i; at < len(m.actions); at++ {
		m.index[m.actions[at].ID] = at
	}
	m.changedLocked()
}

// Parked returns custom bindings saved from removed actions by action ID.
func (m *Map) Parked() map[string][]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string][]string{}
	for id, chords := range m.parked {
		out[id] = slices.Clone(chords)
	}
	return out
}

// Actions returns all registered actions in registration order.
func (m *Map) Actions() []Action {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.actions)
}

func (m *Map) actionLocked(id string) (Action, bool) {
	i, ok := m.index[id]
	if !ok {
		return Action{}, false
	}
	return m.actions[i], true
}

// Action looks up an action by ID.
func (m *Map) Action(id string) (Action, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.actionLocked(id)
}

// Contexts returns registered context names in order.
func (m *Map) Contexts() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.contexts)
}

func (m *Map) keysLocked(id string) []string { return slices.Clone(m.binds[id]) }

// Keys returns bound chords for id, or nil if unbound.
func (m *Map) Keys(id string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.keysLocked(id)
}

// First returns the primary bound chord for id, or empty string if unbound.
func (m *Map) First(id string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if b := m.binds[id]; len(b) > 0 {
		return b[0]
	}
	return ""
}

// Display returns the first sendable chord for id formatted for legends, without locking once the display snapshot is built.
func (m *Map) Display(id string) string {
	return m.displays().display[id]
}

// DisplayAll returns all sendable chords for id formatted and space-separated, without locking once the display snapshot is built.
func (m *Map) DisplayAll(id string) string {
	return m.displays().displayAll[id]
}

// SetShiftApart sets whether the terminal distinguishes ctrl+shift+letter from ctrl+letter.
func (m *Map) SetShiftApart(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on != m.shiftApart {
		m.shiftApart = on
		m.changedLocked()
	}
}

// ShiftApart reports whether ctrl+shift+letter is distinguished from ctrl+letter.
func (m *Map) ShiftApart() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.shiftApart
}

// Vi reports whether vi mode is enabled.
func (m *Map) Vi() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.vi
}

// SetVi enables or disables vi mode and increments the binding version.
func (m *Map) SetVi(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if on != m.vi {
		m.vi = on
		m.changedLocked()
	}
}

// Unsendable returns "cmd" or "kitty" if the terminal cannot send chord, or empty string if sendable.
func (m *Map) Unsendable(chord string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.unsendableLocked(chord)
}

func (m *Map) unsendableLocked(chord string) string {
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

// Sendable returns bound chords for id that the terminal can transmit.
func (m *Map) Sendable(id string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sendableLocked(id)
}

func (m *Map) sendableLocked(id string) []string {
	var out []string
	for _, c := range m.binds[id] {
		if m.unsendableLocked(c) == "" {
			out = append(out, c)
		}
	}
	return out
}

// SetDefault updates default chords for id, applying them if id currently uses its old defaults.
func (m *Map) SetDefault(id string, chords []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.actionLocked(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	parsed, err := parseAll(chords)
	if err != nil {
		return err
	}
	var taken error
	refuse := func(why string) {
		if taken == nil {
			taken = fmt.Errorf("keys: %s", why)
		}
	}
	var snap *Map
	if a.Refuse != nil {
		snap = m.snapshotLocked()
	}
	next := make([]string, 0, len(parsed))
	for _, c := range parsed {
		if slices.Contains(next, c) {
			continue
		}
		if why := barred(a.Context, c); why != "" {
			refuse(why)
			continue
		}
		if holder := m.defaultedLocked(id, a.Context, c); holder != "" {
			refuse(Format(c) + " is bound to " + holder)
			continue
		}
		if a.Refuse != nil {
			if why := a.Refuse(snap, c); why != "" {
				refuse(why)
				continue
			}
		}
		next = append(next, c)
	}
	following := slices.Equal(m.binds[id], a.Default)
	a.Default = next
	m.actions[m.index[id]] = a
	if !following {
		m.changedLocked()
		return taken
	}
	var free []string
	for _, c := range next {
		if h := m.holderLocked(id, c); h != "" {
			refuse(Format(c) + " is bound to " + h)
			continue
		}
		free = append(free, c)
	}
	m.binds[id] = free
	m.changedLocked()
	return taken
}

// Holder returns another action ID in the same context bound to chord, or empty string.
func (m *Map) Holder(id, chord string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.holderLocked(id, chord)
}

func (m *Map) holderLocked(id, chord string) string {
	a, ok := m.actionLocked(id)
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

// Set binds chords to id after validating parsing, reservations, conflicts, and Refuse hooks.
func (m *Map) Set(id string, chords []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setLocked(id, chords); err != nil {
		return err
	}
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == id })
	m.changedLocked()
	return nil
}

func (m *Map) setLocked(id string, chords []string) error {
	a, ok := m.actionLocked(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	var snap *Map
	if a.Refuse != nil {
		snap = m.snapshotLocked()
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
		if h := m.holderLocked(id, c); h != "" {
			return fmt.Errorf("keys: %s is bound to %s", Format(c), h)
		}
		if a.Refuse != nil {
			if why := a.Refuse(snap, c); why != "" {
				return errors.New(why)
			}
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	if m.binds == nil {
		m.binds = map[string][]string{}
	}
	m.binds[id] = out
	return nil
}

// Rebind binds id to a single chord.
func (m *Map) Rebind(id, chord string) error { return m.Set(id, []string{chord}) }

// Add appends chord to id's bindings.
func (m *Map) Add(id, chord string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setLocked(id, append(m.keysLocked(id), chord)); err != nil {
		return err
	}
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == id })
	m.changedLocked()
	return nil
}

// Unbind removes all bindings from id.
func (m *Map) Unbind(id string) error { return m.Set(id, nil) }

// Reset restores id's default chords.
func (m *Map) Reset(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.actionLocked(id)
	if !ok {
		return fmt.Errorf("keys: unknown action %q", id)
	}
	if err := m.setLocked(id, a.Default); err != nil {
		return err
	}
	m.refused = slices.DeleteFunc(m.refused, func(r Refusal) bool { return r.Action == id })
	m.changedLocked()
	return nil
}

// defaults restores all actions to their default chords.
func (m *Map) defaults() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.binds == nil {
		m.binds = map[string][]string{}
	}
	for _, a := range m.actions {
		m.binds[a.ID] = slices.Clone(a.Default)
	}
	m.changedLocked()
}

// AtDefault reports whether id is bound to its default chords.
func (m *Map) AtDefault(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.atDefaultLocked(id)
}

func (m *Map) atDefaultLocked(id string) bool {
	a, ok := m.actionLocked(id)
	return ok && slices.Equal(m.binds[id], a.Default)
}

func (m *Map) buildChordMapLocked() map[string]map[string]string {
	byChord := map[string]map[string]string{}
	for _, a := range m.actions {
		ctx := byChord[a.Context]
		if ctx == nil {
			ctx = map[string]string{}
			byChord[a.Context] = ctx
		}
		for _, c := range m.binds[a.ID] {
			// Each chord binds at most one action per context; keep the first match.
			if _, held := ctx[c]; !held {
				ctx[c] = a.ID
			}
		}
	}
	return byChord
}

func (m *Map) rebuildLocked() {
	m.byChord = m.buildChordMapLocked()
}

// Lookup returns action IDs matching msg in contexts (or Global), falling back to unshifted named keys.
func (m *Map) Lookup(contexts []string, msg tea.KeyPressMsg) []string {
	m.mu.RLock()
	if m.byChord == nil {
		m.mu.RUnlock()
		m.mu.Lock()
		if m.byChord == nil {
			m.rebuildLocked()
		}
		m.mu.Unlock()
		m.mu.RLock()
	}
	defer m.mu.RUnlock()
	return m.lookupLocked(contexts, msg)
}

func (m *Map) lookupLocked(contexts []string, msg tea.KeyPressMsg) []string {
	out := m.lookupChordsLocked(contexts, Chords(msg))
	if len(out) == 0 {
		if plain, ok := Unshifted(msg); ok {
			out = m.lookupChordsLocked(contexts, Chords(plain))
		}
	}
	return out
}

func (m *Map) lookupChordsLocked(contexts []string, chords []string) []string {
	if len(chords) == 0 {
		return nil
	}
	var out []string
	// Check contexts in order followed by Global, skipping duplicates.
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

// InContexts returns actions in contexts in order followed by Global actions.
func (m *Map) InContexts(contexts []string) []Action {
	m.mu.RLock()
	defer m.mu.RUnlock()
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

// modOrder lists the canonical modifier names in chord order with their key modifier bits.
var modOrder = [...]struct {
	name string
	bit  tea.KeyMod
}{{"ctrl", tea.ModCtrl}, {"alt", tea.ModAlt}, {"shift", tea.ModShift}, {"super", tea.ModSuper}, {"hyper", tea.ModHyper}}

// modBit returns the key modifier bit of the canonical modifier name, or false if name is not one.
func modBit(name string) (tea.KeyMod, bool) {
	for _, m := range modOrder {
		if m.name == name {
			return m.bit, true
		}
	}
	return 0, false
}

// modAliases maps modifier aliases to canonical names (meta maps to alt), built on first use.
var modAliases = sync.OnceValue(func() map[string]string {
	return map[string]string{"control": "ctrl", "c": "ctrl", "option": "alt", "opt": "alt", "a": "alt", "s": "shift", "cmd": "super",
		"win": "super", "logo": "super", "mod": "alt", "meta": "alt", "m": "alt"}
})

// special maps named keys to their key codes, built on first use.
var special = sync.OnceValue(func() map[string]rune {
	return map[string]rune{
		"enter": tea.KeyEnter, "tab": tea.KeyTab, "backspace": tea.KeyBackspace, "esc": tea.KeyEscape, "space": tea.KeySpace,
		"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight, "insert": tea.KeyInsert, "delete": tea.KeyDelete,
		"pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown, "home": tea.KeyHome, "end": tea.KeyEnd, "begin": tea.KeyBegin, "find": tea.KeyFind, "select": tea.KeySelect,
		"menu": tea.KeyMenu, "pause": tea.KeyPause, "printscreen": tea.KeyPrintScreen,
		"f1": tea.KeyF1, "f2": tea.KeyF2, "f3": tea.KeyF3, "f4": tea.KeyF4, "f5": tea.KeyF5, "f6": tea.KeyF6, "f7": tea.KeyF7, "f8": tea.KeyF8, "f9": tea.KeyF9, "f10": tea.KeyF10, "f11": tea.KeyF11, "f12": tea.KeyF12,
		"f13": tea.KeyF13, "f14": tea.KeyF14, "f15": tea.KeyF15, "f16": tea.KeyF16, "f17": tea.KeyF17, "f18": tea.KeyF18, "f19": tea.KeyF19, "f20": tea.KeyF20, "f21": tea.KeyF21, "f22": tea.KeyF22, "f23": tea.KeyF23, "f24": tea.KeyF24,
	}
})

// keyAliases maps key name aliases to canonical key names, built on first use.
var keyAliases = sync.OnceValue(func() map[string]string {
	return map[string]string{"escape": "esc", "return": "enter", "pgdn": "pgdown", "pagedown": "pgdown", "pageup": "pgup", "del": "delete",
		"ins": "insert", "bs": "backspace", "spc": "space", "plus": "+", "minus": "-", "comma": ",", "period": ".", "slash": "/",
		"backslash": "\\", "equal": "=", "equals": "="}
})

// keypad maps keypad key codes to their primary equivalents, built on first use.
var keypad = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{tea.KeyKpEnter: tea.KeyEnter, tea.KeyKpUp: tea.KeyUp, tea.KeyKpDown: tea.KeyDown, tea.KeyKpLeft: tea.KeyLeft, tea.KeyKpRight: tea.KeyRight, tea.KeyKpPgUp: tea.KeyPgUp, tea.KeyKpPgDown: tea.KeyPgDown, tea.KeyKpHome: tea.KeyHome, tea.KeyKpEnd: tea.KeyEnd, tea.KeyKpInsert: tea.KeyInsert, tea.KeyKpDelete: tea.KeyDelete, tea.KeyKpBegin: tea.KeyBegin, tea.KeyKpEqual: '=', tea.KeyKpMultiply: '*', tea.KeyKpPlus: '+', tea.KeyKpComma: ',', tea.KeyKpMinus: '-', tea.KeyKpDecimal: '.', tea.KeyKpDivide: '/', tea.KeyKp0: '0', tea.KeyKp1: '1', tea.KeyKp2: '2', tea.KeyKp3: '3', tea.KeyKp4: '4', tea.KeyKp5: '5', tea.KeyKp6: '6', tea.KeyKp7: '7', tea.KeyKp8: '8', tea.KeyKp9: '9'}
})

// specialNames maps key codes back to their key names, built on first use.
var specialNames = sync.OnceValue(func() map[rune]string {
	out := map[rune]string{}
	for n, r := range special() {
		out[r] = n
	}
	return out
})

// shifted maps US keyboard symbols to their shifted characters, built on first use.
var shifted = sync.OnceValue(func() map[rune]rune {
	return map[rune]rune{'`': '~', '1': '!', '2': '@', '3': '#', '4': '$', '5': '%', '6': '^', '7': '&', '8': '*', '9': '(', '0': ')', '-': '_', '=': '+', '[': '{', ']': '}', '\\': '|', ';': ':', '\'': '"', ',': '<', '.': '>', '/': '?'}
})

// parts holds a parsed chord's modifiers, named key, or rune.
type parts struct {
	mods tea.KeyMod
	name string
	r    rune
}

// canon normalizes a parsed chord (folding meta to alt, uppercase to shift+lower, and US shifted symbols).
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
			if s, ok := shifted()[r]; ok {
				r = s
				mods &^= tea.ModShift
			}
		}
	}
	var sb strings.Builder
	for _, m := range modOrder {
		if mods&m.bit != 0 {
			sb.WriteString(m.name)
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

// Parse parses and normalizes a chord string.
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
	aliases := modAliases()
	for _, f := range fields {
		m := strings.ToLower(strings.TrimSpace(f))
		if a, ok := aliases[m]; ok {
			m = a
		}
		bit, ok := modBit(m)
		if !ok {
			return parts{}, fmt.Errorf("keys: %q is not a modifier in %q", f, raw)
		}
		p.mods |= bit
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return parts{}, fmt.Errorf("keys: %q is not a key", raw)
	}
	if a, ok := keyAliases()[strings.ToLower(key)]; ok {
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
	if _, ok := special()[name]; !ok {
		return parts{}, fmt.Errorf("keys: unknown key %q in %q", key, raw)
	}
	p.name = name
	return p, nil
}

// Chords returns all candidate canonical chords for a KeyPressMsg.
func Chords(msg tea.KeyPressMsg) []string {
	var out []string
	pad, names := keypad(), specialNames()
	add := func(mods tea.KeyMod, code rune) {
		if k, ok := pad[code]; ok {
			code = k
		}
		var c string
		if name, ok := names[code]; ok {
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

// Unshifted strips Shift from a named key press, returning false for printable or unshifted keys.
func Unshifted(msg tea.KeyPressMsg) (tea.KeyPressMsg, bool) {
	if msg.Mod&tea.ModShift == 0 {
		return msg, false
	}
	code := msg.Code
	if k, ok := keypad()[code]; ok {
		code = k
	}
	if _, named := specialNames()[code]; !named {
		return msg, false
	}
	msg.Code = code
	msg.Mod &^= tea.ModShift
	return msg, true
}

// IsModifier reports whether msg is a standalone modifier or lock key.
func IsModifier(msg tea.KeyPressMsg) bool {
	switch msg.Code {
	case tea.KeyLeftShift, tea.KeyRightShift, tea.KeyLeftAlt, tea.KeyRightAlt, tea.KeyLeftCtrl, tea.KeyRightCtrl, tea.KeyLeftSuper, tea.KeyRightSuper, tea.KeyLeftMeta, tea.KeyRightMeta, tea.KeyLeftHyper, tea.KeyRightHyper, tea.KeyIsoLevel3Shift, tea.KeyIsoLevel5Shift, tea.KeyCapsLock, tea.KeyNumLock, tea.KeyScrollLock:
		return true
	}
	return false
}

// Captured returns the canonical chord to record for a KeyPressMsg, or false for bare modifiers.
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

// Press constructs a synthetic KeyPressMsg for chord.
func Press(chord string) tea.KeyPressMsg {
	p, err := parse(chord)
	if err != nil {
		return tea.KeyPressMsg{}
	}
	p, _ = parse(canon(p.mods, p.name, p.r))
	typed := p.mods&^tea.ModShift == 0
	if p.name != "" {
		k := tea.KeyPressMsg{Code: special()[p.name], Mod: p.mods}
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

// Format formats chord for display in legends and keymap files (using cmd+ on macOS).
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

// Pair formats two chords as "a/b" in reading order (up/down, left/right), or returns the single bound chord.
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

// ResetAll restores all actions to their default chords.
func (m *Map) ResetAll() {
	m.defaults()
}

// parseAll parses and normalizes all chords, failing on the first invalid chord.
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
