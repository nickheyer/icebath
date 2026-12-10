package tools

import (
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the line editors a process may read its input with make of the text sent to it. The readings followed are emacs-style editing as
// readline, zle, fish, PSReadLine and cmd do it by default, with a fork for each key whose effect differs between them or on a setting the
// floor can't see, vi insert and command mode, the key bindings an inputrc or a bind line sets, and a terminal's own line discipline for a
// program with no line editor. Each reading keeps the lines it ran, so a line is judged after the lines its own reading ran. History is the
// lines sent to the process and the lines it loaded: a recall reads as each of them. What can't be followed, a key bound to what the floor
// can't read, an editor a line opens, more readings or work than the floor follows, marks the reading lost

// Most readings of one text followed at once, past which the reading is lost
const maxEdits = 4096

// Most times a numeric argument repeats a command, past which the reading is lost
const maxRepeat = 4096

// Most entries the kill ring of readline keeps
const maxKills = 10

// Longest line one reading holds, past which the reading is lost
const maxLine = 1 << 18

// Work the readings of one text may take, a unit for each key each reading reads and for each sixteen runes of its line, and for each rune
// read to tell readings apart, past which only the first reading is followed and the reading is lost. Past four times as much the first
// reading alone took more than the floor follows, and the text is refused
const maxWork = 1 << 23

// Most runes the lines of every reading hold at once, past which the rest are given up and the reading is lost
const maxHeld = 1 << 24

// Runes of the texts one line held that undo keeps, past which an undo marks the reading lost
const maxSeen = 1 << 20

// Levels of keyboard macros run inside one another before readline gives up on all of them, as its MAX_MACRO_LEVEL
const maxMacro = 16

// Lines of the history a process loaded that a recall by arrow brings back beside those that name icebath's program, newest first
const maxRecall = 1024

// Kinds of key a terminal sends
const (
	// One rune
	plainKey = iota
	// A run of runes that each type themselves
	textKey
	// ESC and the rune after it, a meta key to emacs-style editing and a command to vi mode
	metaKey
	// ESC [, its parameters and its final byte
	csiKey
	// ESC O and its final byte
	ss3Key
	// ESC with nothing after it
	escapeKey
	// The start of a sequence the text ends inside, which the next text completes
	pendingKey
)

// Modes of editing a reading may be in
const (
	emacsMode = iota
	viInsert
	viCommand
)

// One key of the text
type key struct {
	kind int
	// The rune, the first rune of a run, the rune after ESC, or the final byte
	r rune
	// Parameters of a control sequence
	params string
	// The runes it came from
	raw []rune
	// Offset in runes of the text where it ends
	end int
}

// Whether a terminal sends the rune as itself, typed: no control character
func typable(r rune) bool {
	return r >= 0x20 && r != 0x7f && (r < 0x80 || r >= 0xa0)
}

// Keys of the text as a terminal's line editor reads them: escape sequences whole, ESC and the rune after it as a meta key, a run of typed
// runes as one key that never crosses split, an offset of the runes, unless runs is false
func keysOf(runes []rune, from, split int, runs bool) []key {
	var out []key
	for i := 0; i < len(runes); {
		c := runes[i]
		if typable(c) {
			j := i + 1
			for runs && j < len(runes) && j != split && typable(runes[j]) {
				j++
			}
			kind := plainKey
			if j-i > 1 {
				kind = textKey
			}
			out = append(out, key{kind: kind, r: c, raw: runes[i:j], end: from + j})
			i = j
			continue
		}
		if c != 0x1b {
			out = append(out, key{kind: plainKey, r: c, raw: runes[i : i+1], end: from + i + 1})
			i++
			continue
		}
		if i+1 >= len(runes) {
			out = append(out, key{kind: escapeKey, r: c, raw: runes[i:], end: from + i + 1})
			i++
			continue
		}
		switch runes[i+1] {
		case '[':
			j := i + 2
			for j < len(runes) && runes[j] >= 0x20 && runes[j] <= 0x3f {
				j++
			}
			switch {
			case j >= len(runes):
				out = append(out, key{kind: pendingKey, raw: runes[i:], end: from + len(runes)})
				i = len(runes)
			case runes[j] >= 0x40 && runes[j] <= 0x7e:
				out = append(out, key{kind: csiKey, r: runes[j], params: string(runes[i+2 : j]), raw: runes[i : j+1], end: from + j + 1})
				i = j + 1
			default:
				out = append(out, key{kind: metaKey, r: '[', raw: runes[i : i+2], end: from + i + 2})
				i += 2
			}
		case 'O':
			if i+2 >= len(runes) {
				out = append(out, key{kind: pendingKey, raw: runes[i:], end: from + len(runes)})
				i = len(runes)
				continue
			}
			out = append(out, key{kind: ss3Key, r: runes[i+2], raw: runes[i : i+3], end: from + i + 3})
			i += 3
		default:
			out = append(out, key{kind: metaKey, r: runes[i+1], raw: runes[i : i+2], end: from + i + 2})
			i += 2
		}
	}
	return out
}

// The keys of runes typed one by one, as a key that needs each alone reads them
func runesOf(k key) []key {
	out := make([]key, len(k.raw))
	for i, r := range k.raw {
		out[i] = key{kind: plainKey, r: r, raw: k.raw[i : i+1], end: k.end - len(k.raw) + i + 1}
	}
	return out
}

// An interactive search of the history: the text searched for, the line before it began, and whether it is the prompt of a search that
// runs when Enter ends it rather than one that searches as the text is typed
type searching struct {
	pattern []rune
	orig    string
	prompt  bool
}

// A line a reading ran after the lines it ran before, kept once for every reading that ran the same lines, and whether the text sent now
// typed it
type ran struct {
	text  string
	prev  *ran
	fresh bool
	id    int
}

// What one line a reading ran is kept by
type ranKey struct {
	prev  *ran
	text  string
	fresh bool
}

// Lines of the readings, oldest first
func (r *ran) lines() []string {
	var out []string
	for ; r != nil; r = r.prev {
		out = append(out, r.text)
	}
	slices.Reverse(out)
	return out
}

// Lines of the reading the text sent before typed
func (r *ran) before() int {
	n := 0
	for ; r != nil; r = r.prev {
		if !r.fresh {
			n++
		}
	}
	return n
}

// One way the line editor may stand after the keys read so far
type edit struct {
	line []rune
	at   int
	mark int
	// Kill ring, newest first
	ring []string
	// The last command killed, forward 1 or backward -1, so the next kill joins its text
	killed int
	// Where the last yank put its text, yank[0] < 0 after any other command, and which entry of the ring it was
	yank  [2]int
	yanks int
	// Overwrite mode, and the whole line selected, as PSReadLine's Ctrl+A in Windows mode leaves it
	over, selected bool
	// Numeric argument typed so far, and whether one is being typed
	count    int
	counting bool
	// Key waiting for the next one: x after C-x, v for a quoted insert, ] and [ for a character search forward and back, and in vi command
	// mode r for a replacement and f, F, t and T for a character search
	prefix byte
	search *searching
	// Inside a bracketed paste the editor inserts as text
	pasting bool
	// The line left to recall another, and whether the line moved into the history at all, without which a move down stays on the line
	saved string
	moved bool
	// Emacs-style editing, vi insert mode or vi command mode
	mode int
	// vi: the operator waiting for its motion and the count before it, the last character search, the last pattern searched for, the keys
	// of the last change, which . repeats, and of the change being made
	op           byte
	opCount      int
	find         [2]rune
	lastSearch   string
	change, made []key
	making       bool
	// The lines the reading ran
	ran *ran
	// The line grew past maxLine
	clipped bool
}

// A copy that shares nothing with the edit
func (s *edit) clone() *edit {
	c := s.cloneOn(slices.Clone(s.line))
	c.at, c.selected = s.at, s.selected
	return c
}

// A copy of the edit standing on the line given, the cursor at its end, which never copies the line it leaves
func (s *edit) cloneOn(line []rune) *edit {
	c := *s
	c.line, c.at, c.selected = line, len(line), false
	c.ring = slices.Clone(s.ring)
	c.change = slices.Clip(s.change)
	c.made = slices.Clone(s.made)
	if s.search != nil {
		search := *s.search
		search.pattern = slices.Clone(s.search.pattern)
		c.search = &search
	}
	return &c
}

// What tells two edits apart, so one standing as another does is followed once
func (s *edit) identity() string {
	var b strings.Builder
	b.WriteString(string(s.line))
	ranID := 0
	if s.ran != nil {
		ranID = s.ran.id
	}
	for _, n := range []int{s.at, s.mark, s.killed, s.yank[0], s.yank[1], s.yanks, s.count, s.mode, s.opCount, int(s.find[0]), int(s.find[1]),
		ranID, len(s.change), len(s.made)} {
		b.WriteString("\x00" + strconv.Itoa(n))
	}
	for _, flag := range []bool{s.over, s.selected, s.counting, s.pasting, s.moved, s.making, s.clipped} {
		b.WriteString(strconv.FormatBool(flag))
	}
	b.WriteByte(s.prefix)
	b.WriteByte(s.op)
	if s.search != nil {
		b.WriteString("\x00s" + string(s.search.pattern) + "\x00" + s.search.orig + strconv.FormatBool(s.search.prompt))
	}
	for _, keys := range [][]key{s.change, s.made} {
		b.WriteString("\x00k")
		for _, k := range keys {
			b.WriteString(string(k.raw) + "\x01")
		}
	}
	b.WriteString("\x00" + s.saved + "\x00" + s.lastSearch + "\x00" + strings.Join(s.ring, "\x00"))
	return b.String()
}

// Sets the line, the cursor at its end
func (s *edit) set(text string) {
	s.line = []rune(text)
	s.at = len(s.line)
	s.selected = false
}

// Inserts the runes at the cursor, over what is there in overwrite mode and over the whole line when it is selected. A line that would grow
// past maxLine keeps what fits and is marked clipped
func (s *edit) insert(runes []rune) {
	if s.selected {
		s.line, s.at, s.selected = nil, 0, false
	}
	s.at = min(max(s.at, 0), len(s.line))
	if room := maxLine - len(s.line); len(runes) > room {
		runes, s.clipped = runes[:max(room, 0)], true
	}
	if s.over {
		for _, r := range runes {
			if s.at < len(s.line) {
				s.line[s.at] = r
			} else {
				s.line = append(s.line, r)
			}
			s.at++
		}
		return
	}
	s.line = slices.Insert(s.line, s.at, runes...)
	s.at += len(runes)
}

// Takes the text from one place of the line to another into the kill ring, joined to the last kill when the command before killed too
func (s *edit) kill(from, to, direction, killedBefore int) {
	from, to = min(max(from, 0), len(s.line)), min(max(to, 0), len(s.line))
	if from > to {
		from, to = to, from
	}
	text := string(s.line[from:to])
	s.line = slices.Delete(s.line, from, to)
	switch {
	case s.at >= to:
		s.at -= to - from
	case s.at > from:
		s.at = from
	}
	s.save(text, direction, killedBefore)
}

// Puts killed or copied text in the kill ring, joined to the newest entry when the command before killed too
func (s *edit) save(text string, direction, killedBefore int) {
	switch {
	case killedBefore != 0 && len(s.ring) > 0 && direction < 0:
		s.ring[0] = text + s.ring[0]
	case killedBefore != 0 && len(s.ring) > 0:
		s.ring[0] += text
	case text != "":
		s.ring = append([]string{text}, s.ring...)
		if len(s.ring) > maxKills {
			s.ring = s.ring[:maxKills]
		}
	}
	s.killed = direction
}

// Whether readline counts the rune as part of a word: a letter or a digit
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// Where the word before the cursor starts, words of letters and digits as readline's backward-word reads them
func (s *edit) wordBack(at int) int {
	for at > 0 && !wordRune(s.line[at-1]) {
		at--
	}
	for at > 0 && wordRune(s.line[at-1]) {
		at--
	}
	return at
}

// Where the word after the cursor ends, as readline's forward-word reads it
func (s *edit) wordForward(at int) int {
	for at < len(s.line) && !wordRune(s.line[at]) {
		at++
	}
	for at < len(s.line) && wordRune(s.line[at]) {
		at++
	}
	return at
}

// Where the whitespace delimited word before the cursor starts, as unix-word-rubout reads it
func (s *edit) unixWordBack(at int) int {
	for at > 0 && unicode.IsSpace(s.line[at-1]) {
		at--
	}
	for at > 0 && !unicode.IsSpace(s.line[at-1]) {
		at--
	}
	return at
}

// Where the path component before the cursor starts, as fish's backward-kill-path-component reads it
func (s *edit) componentBack(at int) int {
	separator := func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`/={,}'":@|;<>&`, r) }
	for at > 0 && separator(s.line[at-1]) {
		at--
	}
	for at > 0 && !separator(s.line[at-1]) {
		at--
	}
	return at
}

// Where the start of the word before the cursor is as readline's unix-filename-rubout reads it, a slash ending a word as well as a blank
func (s *edit) filenameBack(at int) int {
	separator := func(r rune) bool { return unicode.IsSpace(r) || r == '/' }
	for at > 0 && separator(s.line[at-1]) {
		at--
	}
	for at > 0 && !separator(s.line[at-1]) {
		at--
	}
	return at
}

// Where the word a completion finishes starts: the last separator before the cursor
func (s *edit) wordStart() int {
	at := min(max(s.at, 0), len(s.line))
	for at > 0 && !unicode.IsSpace(s.line[at-1]) && !strings.ContainsRune(";|&<>()", s.line[at-1]) {
		at--
	}
	return at
}

// The word a completion finishes: from the last separator before the cursor to it
func (s *edit) wordBefore() string {
	return string(s.line[s.wordStart():min(max(s.at, 0), len(s.line))])
}

// A state the reading reaches, and the lines it accepted on the way
type step struct {
	s    *edit
	done []string
}

// The state alone
func one(s *edit) []step {
	return []step{{s: s}}
}

// Each state as a step of its own
func steps(states []*edit) []step {
	out := make([]step, len(states))
	for i, s := range states {
		out[i] = step{s: s}
	}
	return out
}

// What the floor knows of a process beside the text sent to it
type surroundings struct {
	// Words a completion of a process id, a process name, a unit, a package, a variable or a home may finish as that name icebath's program
	completions []string
	// Lines of the history the process may have loaded that the floor never saw, oldest first, and the ones among them that name icebath's
	// program wherever they stand
	history, named []string
	// The key bindings the line editor read from its init files at its start, as an inputrc writes them, and whether they hold more than the
	// floor reads, so any key may be bound to anything
	inputrc string
	unbound bool
	// Text sent to the process before the text the floor reads was let go of, so its kill ring may hold what the floor never saw
	dropped bool
}

// The lines one reading ran, and how many of them the text sent before typed
type sequence struct {
	lines []string
	from  int
}

// The line editing of a text sent to a process, as read
type typing struct {
	// The lines the first reading runs, each ended by Enter, then the line in progress, and the first the new text reaches
	lines []string
	from  int
	// The lines of every other reading
	others []sequence
	// The lines a terminal's own line discipline runs, for a program with no line editor, and the first the new text reaches
	plain     []string
	plainFrom int
	// A reading the floor can't follow: a key bound to what it can't read, an editor a line opens, more readings or work than it follows
	lost bool
	// A recall may have brought back a line of the history the process loaded, and one past those the floor was given
	recalled, beyond bool
	// The first reading alone took more work than the floor follows, so the rest of the text was never read
	exhausted bool
	// The process may have ended and another taken its input, so later lines run where the floor can't be sure
	tainted bool
	// Files a line had the shell read history from
	historyFiles []string
}

// A key sequence of the line editor bound to something else than its default: the keys of a macro, a function of the editor, or a command
// the shell runs. keymap: the mode it is bound in
type binding struct {
	keymap   int
	macro    []rune
	function string
	command  string
}

// The reading in progress
type editing struct {
	states []*edit
	// Every line a reading ran or the process may recall, oldest first, once each, and the same as a set
	history []string
	known   map[string]bool
	// Every text the line held since a reading began it, for undo, the same as a set, the runes they hold, and whether there were more than
	// the floor keeps
	seen      []string
	seenSet   map[string]bool
	seenRunes int
	seenFull  bool
	// Keys of the keyboard macro being recorded, the one recorded last, how deep macros run inside one another now, and whether readline gave
	// up on them
	recording  bool
	macro      []key
	replayed   []key
	macroDepth int
	aborted    bool
	// Whether the key at hand is of the new text
	fresh bool
	// Work taken so far, and the states recalls, searches, undo and words of the history made at the key at hand
	work, fanned int
	// Lines the readings ran, each kept once
	interned map[ranKey]*ran
	// Aliases lines defined, by name
	aliases map[string]string
	// Key sequences bound by the inputrc, by bind lines and by the terminal's special characters, by the runes a terminal sends for them, in
	// each keymap, and every proper start of one
	bindings map[string]map[int]binding
	starts   map[string]bool
	// Runes that type themselves a bound sequence starts with
	typedStarts map[rune]bool
	// The special characters and the longest line of the terminal's own line discipline, once a line changed them with stty
	tty *discipline
	// Lines a recall may bring back, the same for every reading at the key at hand, and those holding a text a search looks for
	candidates []string
	matches    map[string][]string
	// What history expansion and fc make of each line accepted at the key at hand
	expanded map[string][2][]string
	// A line bound keys to what the floor can't read, so every key after it is lost
	rebound bool
	around  surroundings
	out     *typing
}

// What line editing makes of the text sent before and the new text
func typed(sent, data string, around surroundings) *typing {
	runes := []rune(sent + data)
	start := len([]rune(sent))
	e := &editing{known: map[string]bool{}, interned: map[ranKey]*ran{}, aliases: map[string]string{}, bindings: map[string]map[int]binding{},
		starts: map[string]bool{}, typedStarts: map[rune]bool{}, around: around, out: &typing{}}
	// The newest lines of the history the process loaded, and every one that names the program, come back by a recall
	for _, line := range around.history[max(len(around.history)-maxRecall, 0):] {
		e.remember(line)
	}
	for _, line := range around.named {
		e.remember(line)
	}
	e.bindAll(around.inputrc, emacsMode)
	e.rebound = around.unbound
	e.states = []*edit{{yank: [2]int{-1, -1}}, {yank: [2]int{-1, -1}, mode: viInsert}}
	e.restart()
	var pending []key
	queue := keysOf(runes, 0, start, true)
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		if k.kind == textKey {
			// A run of typed runes is cut where a bound sequence may start or go on, so each such rune is read alone
			cut := -1
			if len(pending) > 0 {
				cut = 1
			} else if at := slices.IndexFunc(k.raw, func(r rune) bool { return e.typedStarts[r] }); at >= 0 {
				cut = max(at, 1)
			}
			if cut > 0 && cut < len(k.raw) {
				head, tail := k.raw[:cut], k.raw[cut:]
				first := key{kind: textKey, r: head[0], raw: head, end: k.end - len(tail)}
				if len(head) == 1 {
					first.kind = plainKey
				}
				rest := key{kind: textKey, r: tail[0], raw: tail, end: k.end}
				if len(tail) == 1 {
					rest.kind = plainKey
				}
				queue = append([]key{first, rest}, queue...)
				continue
			}
		}
		if !e.fresh && k.end > start {
			e.fresh = true
		}
		pending = append(pending, k)
		pressed := rawOf(pending)
		if e.starts[pressed] {
			continue
		}
		if b, ok := e.bindings[pressed]; ok {
			e.bound(pending, b)
			pending = nil
			continue
		}
		for _, p := range pending {
			e.key(p)
		}
		pending = nil
	}
	for _, p := range pending {
		e.key(p)
	}
	e.fresh = true
	e.candidates, e.matches = nil, map[string][]string{}
	// Each reading's lines, then the line in progress as it leaves it, a search not ended standing on each line it may end on
	seen := map[string]bool{}
	for i, s := range e.states {
		progress := []string{string(s.line)}
		if s.search != nil {
			progress = nil
			for _, t := range e.ended(s) {
				progress = append(progress, string(t.line))
			}
		}
		for _, text := range progress {
			seq := sequence{lines: append(s.ran.lines(), text), from: s.ran.before()}
			id := strconv.Itoa(s.ranID()) + "\x00" + text
			if seen[id] {
				continue
			}
			seen[id] = true
			if i == 0 && e.out.lines == nil {
				e.out.lines, e.out.from = seq.lines, seq.from
				continue
			}
			e.out.others = append(e.out.others, seq)
		}
	}
	// The terminal's own line discipline: with the line limit of a canonical terminal of this system, without it, and with the special
	// characters a stty line set, each a reading of its own
	e.out.plain, e.out.plainFrom = plainLines(runes, start, standard)
	unlimited := standard
	unlimited.limit = 0
	disciplines := []discipline{unlimited}
	if e.tty != nil {
		changed := *e.tty
		disciplines = append(disciplines, changed)
		changed.limit = 0
		disciplines = append(disciplines, changed)
	}
	for _, tty := range disciplines {
		lines, from := plainLines(runes, start, tty)
		if !slices.Equal(lines, e.out.plain) {
			e.out.others = append(e.out.others, sequence{lines: lines, from: from})
		}
	}
	return e.out
}

// The id of the lines the reading ran, 0 for none
func (s *edit) ranID() int {
	if s.ran == nil {
		return 0
	}
	return s.ran.id
}

// The runes of keys in a row
func rawOf(keys []key) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(string(k.raw))
	}
	return b.String()
}

// The line ran after the lines of the reading, kept once
func (e *editing) intern(prev *ran, text string, fresh bool) *ran {
	k := ranKey{prev: prev, text: text, fresh: fresh}
	if r, ok := e.interned[k]; ok {
		return r
	}
	r := &ran{text: text, prev: prev, fresh: fresh, id: len(e.interned) + 1}
	e.interned[k] = r
	return r
}

// Begins the texts a line held, for undo, with the empty line
func (e *editing) restart() {
	e.seen, e.seenSet, e.seenRunes, e.seenFull = []string{""}, map[string]bool{"": true}, 0, false
}

// Keeps a text the line held for undo. Reading the texts takes work, past maxSeen runes of which the floor keeps no more
func (e *editing) held(line []rune) {
	if e.seenFull {
		return
	}
	e.seenRunes += len(line)
	if e.seenRunes > maxSeen || len(e.seen) >= maxEdits {
		e.seenFull = true
		return
	}
	if text := string(line); !e.seenSet[text] {
		e.seen, e.seenSet[text] = append(e.seen, text), true
	}
}

// Takes work, true once the readings took more than the floor follows
func (e *editing) spend(n int) bool {
	e.work += n
	return e.work > maxWork
}

// Takes n more states made at the key at hand, false once they are more than the floor follows of all the readings, when the reading is lost
func (e *editing) fan(n int) bool {
	e.fanned += n
	if e.fanned > 4*maxEdits {
		e.out.lost = true
		return false
	}
	return true
}

// Reads one key in every reading
func (e *editing) key(k key) {
	if e.recording {
		e.macro = append(e.macro, k)
	}
	e.advance(func(s *edit) []step { return e.apply(s, k) })
}

// Reads the keys of a bound sequence in every reading: its default reading, and in each reading of a mode it is bound in, the binding's
func (e *editing) bound(keys []key, bindings map[int]binding) {
	if e.recording {
		e.macro = append(e.macro, keys...)
	}
	e.advance(func(s *edit) []step {
		out := e.run(one(s.clone()), keys)
		if b, ok := bindings[s.mode]; ok {
			out = append(out, e.action(s, b, keys)...)
		}
		return out
	})
}

// Moves every reading on by what read does to it: the lines each accepts are the lines it ran, with what history expansion and fc make of
// them, and each is history from then on. Past the work the floor follows only the first reading goes on
func (e *editing) advance(read func(s *edit) []step) {
	if e.out.exhausted {
		return
	}
	if e.rebound {
		e.out.lost = true
	}
	// A key costs a unit, and the runes after the cursor that an insert or a delete moves
	cost := 0
	for _, s := range e.states {
		cost += 1 + (len(s.line)-min(max(s.at, 0), len(s.line)))/16
	}
	if e.spend(cost) && len(e.states) > 1 {
		e.states, e.out.lost = e.states[:1], true
	}
	if e.work > 4*maxWork {
		e.out.exhausted, e.out.lost = true, true
		return
	}
	e.candidates, e.matches, e.expanded, e.fanned = nil, map[string][]string{}, map[string][2][]string{}, 0
	var next []*edit
	accepted := true
	held := 0
	for _, s := range e.states {
		if len(next) > 4*maxEdits || (e.work > maxWork || held > maxHeld) && len(next) > 0 {
			// More readings, work or runes held than the floor follows: the rest are given up
			e.out.lost = true
			break
		}
		for _, st := range read(s) {
			accepted = accepted && len(st.done) > 0
			held += len(st.s.line)
			next = append(next, e.ranLines(st)...)
		}
	}
	for _, s := range next {
		if s.clipped {
			e.out.lost = true
		}
	}
	if len(next) > len(e.states) {
		next = e.dedupe(next)
	}
	e.states = next
	if accepted {
		// Every reading began a new line, whose undo starts from nothing
		e.restart()
	}
	for _, s := range e.states {
		if s.search == nil {
			e.held(s.line)
		}
	}
}

// The states a step leaves: its own with the lines it accepted run, and for a line history expansion or fc changes, a state that ran each
// text it may run as instead and one standing on it unrun, as histverify leaves it, and for a line whose expansion fails, one that ran
// nothing and one standing on the line unrun, as histreedit leaves it
func (e *editing) ranLines(st step) []*edit {
	out := []*edit{st.s}
	for i, text := range st.done {
		last := i == len(st.done)-1
		result, ok := e.expanded[text]
		if !ok {
			runs, printed, designated := e.expansions(text)
			runs = append(runs, e.commands(text)...)
			e.remember(text)
			for _, expanded := range slices.Concat(runs, printed) {
				e.remember(expanded)
			}
			failed := []string(nil)
			if designated && len(runs) == 0 && len(printed) == 0 {
				failed = []string{text}
			}
			result = [2][]string{runs, failed}
			e.expanded[text] = result
		}
		runs, failed := result[0], result[1]
		var next []*edit
		for _, s := range out {
			prev := s.ran
			s.ran = e.intern(prev, text, e.fresh)
			next = append(next, s)
			for _, expanded := range runs {
				t := s.clone()
				t.ran = e.intern(prev, expanded, e.fresh)
				next = append(next, t)
				if last {
					verify := s.clone()
					verify.ran = prev
					verify.set(expanded)
					next = append(next, verify)
				}
			}
			if len(failed) > 0 {
				none := s.clone()
				none.ran = prev
				next = append(next, none)
				if last {
					again := s.clone()
					again.ran = prev
					again.set(text)
					next = append(next, again)
				}
			}
		}
		out = next
	}
	return out
}

// Keeps a line as history
func (e *editing) remember(text string) {
	if !e.known[text] {
		e.history, e.known[text] = append(e.history, text), true
	}
}

// Every line a recall may bring back, newest first: the history, the lines the readings hold now, and the lines they left to recall another
func (e *editing) recallable() []string {
	if e.candidates != nil {
		return e.candidates
	}
	out := slices.Clone(e.history)
	slices.Reverse(out)
	added := map[string]bool{}
	for _, t := range e.states {
		for _, text := range []string{string(t.line), t.saved} {
			if !e.known[text] && !added[text] {
				out, added[text] = append(out, text), true
			}
		}
	}
	e.spend(len(out))
	e.candidates = out
	if len(e.around.history) > maxRecall {
		e.out.beyond = true
	}
	return out
}

// Every line a recall may bring back, with the extra ones, and with the lines of the loaded history past those followed that hold the
// pattern
func (e *editing) holding(pattern string, extra ...string) []string {
	base, ok := e.matches[pattern]
	if !ok {
		base = slices.Clone(e.recallable())
		if pattern != "" {
			for _, line := range e.around.history {
				if !e.known[line] && strings.Contains(line, pattern) {
					base = append(base, line)
				}
			}
			e.spend(len(e.around.history))
		}
		if e.matches != nil {
			e.matches[pattern] = base
		}
	}
	out := base
	for _, text := range extra {
		if !slices.Contains(out, text) {
			out = append(slices.Clip(out), text)
		}
	}
	return out
}

// The states without repeats in their order, past maxEdits or the work the floor follows the reading lost
func (e *editing) dedupe(states []*edit) []*edit {
	seen := map[string]bool{}
	out := states[:0:0]
	held := 0
	for _, s := range states {
		size := len(s.line) + len(s.saved) + 1
		for _, kill := range s.ring {
			size += len(kill)
		}
		held += len(s.line)
		if (e.spend(size) || held > maxHeld) && len(out) > 0 {
			e.out.lost = true
			break
		}
		id := s.identity()
		if seen[id] {
			continue
		}
		if len(out) >= maxEdits {
			e.out.lost = true
			break
		}
		seen[id] = true
		out = append(out, s)
	}
	return out
}

// A state that accepted its line: the next line begins empty in the mode a vi reading starts a line in, the kill ring kept
func (e *editing) accept(s *edit) step {
	text := string(s.line)
	fresh := &edit{ring: s.ring, over: s.over && s.mode == emacsMode, yank: [2]int{-1, -1}, mode: s.mode, ran: s.ran, find: s.find,
		lastSearch: s.lastSearch, change: s.change}
	if fresh.mode == viCommand {
		fresh.mode = viInsert
	}
	return step{s: fresh, done: []string{text}}
}

// Runs keys on the steps in turn, as a quoted insert's rest, a binding or a macro does
func (e *editing) run(steps []step, keys []key) []step {
	for _, k := range keys {
		if e.aborted {
			break
		}
		var next []step
		for _, st := range steps {
			if e.spend(1) && len(next) > 0 {
				break
			}
			for _, r := range e.apply(st.s, k) {
				next = append(next, step{s: r.s, done: slices.Concat(st.done, r.done)})
			}
			if len(next) > maxEdits {
				e.out.lost = true
				break
			}
		}
		steps = next
	}
	return steps
}

// Runs a keyboard macro or a bound macro in each state, as readline does, giving up on every macro running when they nest past maxMacro
func (e *editing) replay(s *edit, keys []key) []step {
	if e.macroDepth >= maxMacro {
		e.aborted = true
		return one(s)
	}
	e.macroDepth++
	out := e.run(one(s), keys)
	e.macroDepth--
	if e.macroDepth == 0 {
		e.aborted = false
	}
	return out
}

// Reads one key in one state: the states it may become, each with the lines it accepted. The first is the state's own reading, every other
// a reading where the editors differ
func (e *editing) apply(s *edit, k key) []step {
	if k.kind == pendingKey {
		return one(s)
	}
	s.at = min(max(s.at, 0), len(s.line))
	if k.kind == textKey && (s.prefix != 0 || s.search != nil || s.counting || s.mode == viCommand || s.op != 0) {
		return e.run(one(s), runesOf(k))
	}
	// The keys of a vi change being made, which . repeats: the ESC that ends its insert is kept as it leaves insert mode
	if s.making && (s.mode == viInsert && k.kind != escapeKey && k.kind != metaKey || s.mode == viCommand && (s.op != 0 || s.prefix != 0)) {
		s.made = append(s.made, k)
	}
	if s.mode == viCommand {
		return e.viCommandKey(s, k)
	}
	switch s.prefix {
	case 'v':
		s.prefix = 0
		s.insert(k.raw[:1])
		return e.run(one(s), keysOf(k.raw[1:], k.end, -1, false))
	case ']', '[':
		forward := s.prefix == ']'
		s.prefix = 0
		if k.kind == plainKey {
			s.charSearch(k.r, forward, 1)
		}
		return one(s)
	case 'x':
		s.prefix = 0
		return e.ctrlX(s, k)
	}
	if s.search != nil {
		return e.searchKey(s, k)
	}
	if s.pasting {
		if k.kind == csiKey && k.r == '~' && k.params == "201" {
			s.pasting = false
			return one(s)
		}
		s.insert([]rune(strings.ReplaceAll(string(k.raw), "\r", "\n")))
		return one(s)
	}
	if s.mode == viInsert {
		return e.viInsertKey(s, k)
	}
	// A numeric argument: M-digit starts one, a digit after it goes on with it
	if k.kind == metaKey && k.r >= '0' && k.r <= '9' || s.counting && k.kind == plainKey && k.r >= '0' && k.r <= '9' {
		if !s.counting {
			s.count = 0
		}
		s.count, s.counting = s.count*10+int(k.r-'0'), true
		if s.count > maxRepeat {
			e.out.lost = true
			s.count = maxRepeat
		}
		return one(s)
	}
	if k.kind == metaKey && k.r == '-' {
		// A negative argument turns most commands around, which the reading does not follow
		e.out.lost = true
		return one(s)
	}
	repeat := 1
	if s.counting {
		repeat, s.count, s.counting = max(s.count, 1), 0, false
	}
	killedBefore, yankBefore := s.killed, s.yank
	s.killed, s.yank = 0, [2]int{-1, -1}
	switch k.kind {
	case plainKey:
		return e.plain(s, k, repeat, killedBefore)
	case textKey:
		e.typeRun(s, k.raw)
		return one(s)
	case metaKey:
		return e.meta(s, k, repeat, killedBefore, yankBefore)
	case escapeKey:
		// ESC alone: a meta prefix waiting for the next text, or PSReadLine and cmd clearing the line
		cleared := s.clone()
		cleared.line, cleared.at, cleared.selected = nil, 0, false
		return []step{{s: s}, {s: cleared}}
	case csiKey, ss3Key:
		return e.sequence(s, k, repeat, killedBefore)
	}
	return one(s)
}

// Inserts a run of typed runes, keeping each text the line held on the way for undo
func (e *editing) typeRun(s *edit, runes []rune) {
	from := s.at
	if s.selected {
		from = 0
	}
	s.insert(runes)
	n := s.at - from
	if s.over {
		return
	}
	for i := 1; i < n && !e.seenFull; i++ {
		e.held(slices.Concat(s.line[:from+i], s.line[from+n:]))
	}
}

// Repeats a change of the state
func repeated(s *edit, n int, change func()) []step {
	for range n {
		change()
	}
	return one(s)
}

// Reads a key of one rune
func (e *editing) plain(s *edit, k key, repeat, killedBefore int) []step {
	switch r := k.r; r {
	case 0x00:
		s.mark = s.at
	case 0x01:
		// Beginning of line, or PSReadLine's select all in Windows mode
		selected := s.clone()
		selected.selected = true
		s.at, s.selected = 0, false
		return []step{{s: s}, {s: selected}}
	case 0x02:
		s.selected = false
		return repeated(s, repeat, func() { s.at = max(s.at-1, 0) })
	case 0x03:
		// An interrupt drops the line
		s.line, s.at, s.selected, s.saved, s.moved = nil, 0, false, "", false
	case 0x04:
		if len(s.line) == 0 {
			// End of file at an empty line: the shell may end and another program read what follows
			e.out.tainted = true
			return one(s)
		}
		return e.deleteForward(s, repeat)
	case 0x05:
		return e.toEnd(s)
	case 0x06:
		if s.at >= len(s.line) {
			return e.toEnd(s)
		}
		s.selected = false
		return repeated(s, repeat, func() { s.at = min(s.at+1, len(s.line)) })
	case 0x07, 0x0c, 0x1e:
	case 0x08, 0x7f:
		return e.deleteBack(s, repeat)
	case 0x09:
		return e.complete(s)
	case 0x0a, 0x0d:
		return []step{e.accept(s)}
	case 0x0b:
		s.kill(s.at, len(s.line), 1, killedBefore)
	case 0x0e:
		return e.recall(s, false)
	case 0x0f:
		// Accepts the line and, for a line recalled from the history, recalls the one after it
		done := e.accept(s)
		if !s.moved {
			return []step{done}
		}
		done.s.moved = true
		var out []step
		for _, r := range e.recall(done.s, false) {
			out = append(out, step{s: r.s, done: done.done})
		}
		return out
	case 0x10:
		return e.recall(s, true)
	case 0x11:
		// The terminal's XON, or readline's quoted insert when the terminal leaves C-q to it
		quoted := s.clone()
		quoted.prefix = 'v'
		return []step{{s: s}, {s: quoted}}
	case 0x12:
		s.search = &searching{orig: string(s.line)}
		e.out.recalled = true
	case 0x13:
		// The terminal's XOFF, or a forward search of the history
		search := s.clone()
		search.search = &searching{orig: string(s.line)}
		e.out.recalled = true
		return []step{{s: s}, {s: search}}
	case 0x14:
		return repeated(s, repeat, s.transpose)
	case 0x15:
		// readline kills from the cursor back, zle's and PSReadLine's kill-whole-line all of it
		whole := s.clone()
		whole.kill(0, len(whole.line), -1, killedBefore)
		s.kill(0, s.at, -1, killedBefore)
		return []step{{s: s}, {s: whole}}
	case 0x16:
		// Quoted insert in readline and the terminal's discipline alike; PSReadLine pastes the clipboard, which the reading can't see
		e.out.lost = true
		s.prefix = 'v'
	case 0x17:
		// readline's unix-word-rubout, fish's backward-kill-path-component, a word of letters and digits as PSReadLine reads it
		component, word := s.clone(), s.clone()
		component.kill(component.componentBack(component.at), component.at, -1, killedBefore)
		word.kill(word.wordBack(word.at), word.at, -1, killedBefore)
		s.kill(s.unixWordBack(s.at), s.at, -1, killedBefore)
		return []step{{s: s}, {s: component}, {s: word}}
	case 0x18:
		s.prefix = 'x'
	case 0x19:
		if len(s.ring) == 0 && e.around.dropped {
			// The kill ring may hold what was killed in text the floor let go of
			e.out.lost = true
		}
		return repeated(s, repeat, func() { s.yankTop() })
	case 0x1a, 0x1c:
		// The shell may keep the line through a stop or quit signal, or drop it; PSReadLine undoes with C-z
		dropped := s.clone()
		dropped.line, dropped.at = nil, 0
		return append([]step{{s: s}, {s: dropped}}, e.undo(s.clone())[1:]...)
	case 0x1d:
		s.prefix = ']'
	case 0x1f:
		return e.undo(s)
	default:
		if unicode.IsControl(r) && r < 0x20 {
			// A control key readline leaves unbound rings the bell
			return one(s)
		}
		for range repeat {
			if s.clipped {
				break
			}
			s.insert([]rune{r})
		}
	}
	return one(s)
}

// Deletes the character before the cursor, a blank put in its place in overwrite mode, the whole line when it is selected
func (e *editing) deleteBack(s *edit, repeat int) []step {
	if s.selected {
		s.line, s.at, s.selected = nil, 0, false
		return one(s)
	}
	for range repeat {
		if s.at <= 0 || s.at > len(s.line) {
			s.at = min(max(s.at, 0), len(s.line))
			break
		}
		if s.over {
			s.line[s.at-1] = ' '
		} else {
			s.line = slices.Delete(s.line, s.at-1, s.at)
		}
		s.at--
	}
	return one(s)
}

// Deletes the character at the cursor, the whole line when it is selected
func (e *editing) deleteForward(s *edit, repeat int) []step {
	if s.selected {
		s.line, s.at, s.selected = nil, 0, false
		return one(s)
	}
	for range repeat {
		if s.at < 0 || s.at >= len(s.line) {
			break
		}
		s.line = slices.Delete(s.line, s.at, s.at+1)
	}
	return one(s)
}

// End of line, which fish's autosuggestion turns into the rest of a line from history, or a completion, when the cursor is already there
func (e *editing) toEnd(s *edit) []step {
	s.selected = false
	if s.at < len(s.line) || len(s.line) == 0 {
		s.at = len(s.line)
		return one(s)
	}
	out := one(s)
	current := string(s.line)
	e.out.recalled = true
	for _, text := range e.holding(current) {
		if text != current && strings.HasPrefix(text, current) {
			t := s.clone()
			t.set(text)
			out = append(out, step{s: t})
		}
	}
	if s.wordBefore() == "" {
		return out
	}
	return append(out, e.complete(s.clone())[1:]...)
}

// Swaps the character before the cursor with the one at it, the two before it at the end of the line, as transpose-chars does
func (s *edit) transpose() {
	n := len(s.line)
	if n < 2 || s.at <= 0 {
		return
	}
	at := min(s.at, n)
	if at == n {
		s.line[n-2], s.line[n-1] = s.line[n-1], s.line[n-2]
		return
	}
	s.line[at-1], s.line[at] = s.line[at], s.line[at-1]
	s.at = at + 1
}

// Yanks the newest kill at the cursor, nothing once the line is past maxLine
func (s *edit) yankTop() {
	if len(s.ring) == 0 || s.clipped {
		return
	}
	start := s.at
	s.insert([]rune(s.ring[0]))
	s.yank, s.yanks = [2]int{start, s.at}, 0
}

// Moves the cursor to the count-th instance of the rune after it, or before it, and whether it found one
func (s *edit) charSearch(r rune, forward bool, count int) bool {
	at := s.at
	for range max(count, 1) {
		found := -1
		if forward {
			for i := at + 1; i < len(s.line); i++ {
				if s.line[i] == r {
					found = i
					break
				}
			}
		} else {
			for i := min(at, len(s.line)) - 1; i >= 0; i-- {
				if s.line[i] == r {
					found = i
					break
				}
			}
		}
		if found < 0 {
			return false
		}
		at = found
	}
	s.at = at
	return true
}

// Reads a meta key, ESC and a rune, as emacs-style editing binds it
func (e *editing) meta(s *edit, k key, repeat, killedBefore int, yankBefore [2]int) []step {
	s.selected = false
	switch k.r {
	case 'b', 'B':
		return repeated(s, repeat, func() { s.at = s.wordBack(s.at) })
	case 'f', 'F':
		return repeated(s, repeat, func() { s.at = s.wordForward(s.at) })
	case 'd', 'D':
		return repeated(s, repeat, func() { s.kill(s.at, s.wordForward(s.at), 1, killedBefore); killedBefore = 1 })
	case 0x7f, 0x08:
		return repeated(s, repeat, func() { s.kill(s.wordBack(s.at), s.at, -1, killedBefore); killedBefore = -1 })
	case 't', 'T':
		return repeated(s, repeat, s.transposeWords)
	case 'u', 'U', 'l', 'L', 'c', 'C':
		return repeated(s, repeat, func() { s.caseWord(unicode.ToLower(k.r)) })
	case 'y', 'Y':
		if yankBefore[0] >= 0 && len(s.ring) > 0 {
			if e.around.dropped && s.yanks+1 >= len(s.ring) {
				// The older kills may be ones made in text the floor let go of
				e.out.lost = true
			}
			s.yanks = (s.yanks + 1) % len(s.ring)
			from, to := min(yankBefore[0], len(s.line)), min(yankBefore[1], len(s.line))
			s.line = slices.Delete(s.line, from, to)
			s.at = from
			s.insert([]rune(s.ring[s.yanks]))
			s.yank = [2]int{from, s.at}
		}
	case '.', '_':
		// yank-last-arg: the last word of a line of the history, or the word a numeric argument counts
		if repeat > 1 {
			return e.lastArgument(s, repeat)
		}
		return e.lastArgument(s, -1)
	case 0x19:
		// yank-nth-arg: the first argument of a line of the history, or the word a numeric argument counts
		return e.lastArgument(s, repeat)
	case '<', '>':
		return e.recall(s, k.r == '<')
	case 'p', 'P', 'n', 'N':
		s.search = &searching{orig: string(s.line), prompt: true}
		e.out.recalled = true
	case 'r', 'R', 0x12:
		return e.undo(s)
	case '#':
		// insert-comment: the line runs as a comment
		s.at = 0
		s.insert([]rune("#"))
		return []step{e.accept(s)}
	case '\\':
		from, to := s.at, s.at
		for from > 0 && (s.line[from-1] == ' ' || s.line[from-1] == '\t') {
			from--
		}
		for to < len(s.line) && (s.line[to] == ' ' || s.line[to] == '\t') {
			to++
		}
		s.line = slices.Delete(s.line, from, to)
		s.at = from
	case ' ':
		s.mark = s.at
	case 0x09, 0x1b, '*', '/', '!', '$', '@', '~', 'g', '{':
		return e.complete(s)
	case 0x05:
		// shell-expand-line puts in the aliases, history, variables and substitutions of the line, some of which the reading can't see
		e.out.lost = true
		return e.expandLine(s, true)
	case '^':
		return e.expandLine(s, false)
	case 0x1d:
		s.prefix = '['
	}
	return one(s)
}

// The line as history expansion leaves it, and with aliases the line set put in for its first word, beside the line as it is
func (e *editing) expandLine(s *edit, aliases bool) []step {
	out := one(s)
	text := string(s.line)
	runs, printed, _ := e.expansions(text)
	var texts []string
	texts = append(texts, runs...)
	texts = append(texts, printed...)
	if aliases {
		for _, words := range commandWords(text) {
			if value, ok := e.aliases[words[0]]; ok {
				texts = append(texts, strings.Replace(text, words[0], value, 1))
			}
		}
	}
	for _, expanded := range texts {
		t := s.clone()
		t.set(expanded)
		out = append(out, step{s: t})
	}
	return out
}

// Swaps the word before the cursor with the word after it, as transpose-words does, the cursor after both
func (s *edit) transposeWords() {
	end2 := s.wordForward(s.at)
	start2 := s.wordBack(end2)
	start1 := s.wordBack(start2)
	end1 := start1
	for end1 < len(s.line) && wordRune(s.line[end1]) {
		end1++
	}
	if start1 == start2 || end1 > start2 || start2 >= end2 {
		return
	}
	w1, middle, w2 := slices.Clone(s.line[start1:end1]), slices.Clone(s.line[end1:start2]), slices.Clone(s.line[start2:end2])
	swapped := slices.Concat(s.line[:start1], w2, middle, w1, s.line[end2:])
	s.line, s.at = swapped, end2
}

// Changes the case of the word after the cursor: u upper, l lower, c capitalized, the cursor after it
func (s *edit) caseWord(mode rune) {
	end := s.wordForward(s.at)
	first := true
	for i := s.at; i < end; i++ {
		switch {
		case !wordRune(s.line[i]):
		case mode == 'u' || mode == 'c' && first:
			s.line[i] = unicode.ToUpper(s.line[i])
			first = false
		default:
			s.line[i] = unicode.ToLower(s.line[i])
			first = false
		}
	}
	s.at = end
}

// Reads the key after C-x
func (e *editing) ctrlX(s *edit, k key) []step {
	if k.kind != plainKey {
		e.out.lost = true
		return one(s)
	}
	switch k.r {
	case 0x15:
		return e.undo(s)
	case 0x18:
		mark := min(max(s.mark, 0), len(s.line))
		s.mark, s.at = s.at, mark
	case 0x05:
		// edit-and-execute-command opens an editor, which the rest of the text drives
		e.out.lost, e.out.recalled = true, true
	case 0x7f, 0x08:
		s.kill(0, s.at, -1, 0)
	case '(':
		e.recording, e.macro = true, nil
	case ')':
		if e.recording {
			e.recording = false
			e.replayed = slices.Clone(e.macro[:max(len(e.macro)-2, 0)])
		}
	case 'e':
		return e.replay(s, e.replayed)
	case '*':
		return e.complete(s)
	case 0x12:
		// Reading the init file again may bind any key to anything
		e.out.lost = true
	case 'g', 0x16, 0x07, '!', '$', '@', '/', '~':
	default:
		e.out.lost = true
	}
	return one(s)
}

// Reads a control sequence of a key: arrows, Home, End, Delete, Insert, Page Up and Down, a bracketed paste, a function key
func (e *editing) sequence(s *edit, k key, repeat, killedBefore int) []step {
	// What an editor that leaves the sequence unbound puts on the line: the final byte, or the parameters and it
	junk := func(out []step) []step {
		for _, text := range []string{string(k.r), k.params + string(k.r)} {
			if text == "" {
				continue
			}
			t := s.clone()
			t.insert([]rune(text))
			out = append(out, step{s: t})
		}
		return out
	}
	modified := strings.Contains(k.params, ";") || k.kind == csiKey && k.params != "" && k.r != '~'
	switch k.r {
	case 'A', 'B':
		out := e.recall(s.clone(), k.r == 'A')
		if modified {
			out = junk(append(out, step{s: s.clone()}))
		}
		return out
	case 'C', 'D':
		forward := k.r == 'C'
		out := e.arrow(s.clone(), forward, repeat)
		if modified {
			word := s.clone()
			word.selected = false
			for range repeat {
				if forward {
					word.at = word.wordForward(word.at)
				} else {
					word.at = word.wordBack(word.at)
				}
			}
			out = append(out, step{s: word}, step{s: s.clone()})
			out = junk(out)
		}
		return out
	case 'H':
		s.at, s.selected = 0, false
		return e.withJunk(s, modified, junk)
	case 'F':
		return e.toEnd(s)
	case 'Z':
		return append(e.complete(s.clone()), junk(one(s))[1:]...)
	case 'M':
		if k.kind == ss3Key {
			// Enter of the keypad, which an editor may accept the line on or leave unbound
			return append([]step{e.accept(s.clone())}, junk(one(s))...)
		}
	case '~':
		switch strings.SplitN(k.params, ";", 2)[0] {
		case "1", "7":
			s.at, s.selected = 0, false
			return e.withJunk(s, modified, junk)
		case "4", "8":
			return e.toEnd(s)
		case "3":
			out := e.deleteForward(s.clone(), repeat)
			if modified {
				word := s.clone()
				word.kill(word.at, word.wordForward(word.at), 1, killedBefore)
				out = append(out, step{s: word})
			}
			return junk(out)
		case "2":
			over := s.clone()
			over.over = !over.over
			return junk([]step{{s: s}, {s: over}})
		case "5", "6":
			return junk(e.recall(s, k.params == "5"))
		case "200":
			// A bracketed paste: an editor that knows it inserts the text, one that does not reads its keys
			pasting := s.clone()
			pasting.pasting = true
			return junk([]step{{s: s}, {s: pasting}})
		case "201":
			return junk(one(s))
		}
	}
	// A function key or a sequence the reading can't classify, which an editor may bind to anything, cmd's F keys among them recalling
	e.out.lost, e.out.recalled = true, true
	return junk(one(s))
}

// The state, and with modifiers what an editor leaving the key unbound puts on the line
func (e *editing) withJunk(s *edit, modified bool, junk func([]step) []step) []step {
	if modified {
		return junk(one(s))
	}
	return one(s)
}

// A left or right arrow: one character, or fish's autosuggestion at the end of the line
func (e *editing) arrow(s *edit, forward bool, repeat int) []step {
	s.selected = false
	if forward && s.at >= len(s.line) {
		return e.toEnd(s)
	}
	for range repeat {
		if forward {
			s.at = min(s.at+1, len(s.line))
		} else {
			s.at = max(s.at-1, 0)
		}
	}
	return one(s)
}

// A recall of history: the state stands on each line a recall may bring back, newest first, the cursor at its end, and where it was too
// when it was inside the line, as history-preserve-point keeps it
func (e *editing) recall(s *edit, older bool) []step {
	if !older && !s.moved {
		// Below the newest line of the history there is nothing to move down to
		return one(s)
	}
	e.out.recalled = true
	s.moved = true
	keep := s.at < len(s.line)
	candidates := e.recallable()
	if !e.fan(len(candidates)) {
		return one(s)
	}
	saved := s.saved
	if saved == "" {
		saved = string(s.line)
	}
	var out []step
	for _, text := range candidates {
		runes := []rune(text)
		for i, at := range []int{len(runes), min(s.at, len(runes))} {
			if i == 1 && (!keep || at == len(runes)) {
				continue
			}
			t := s.cloneOn(slices.Clone(runes))
			t.at, t.saved = at, saved
			if t.mode == viCommand {
				t.at = min(t.at, max(len(runes)-1, 0))
			}
			out = append(out, step{s: t})
		}
	}
	if len(out) == 0 {
		return one(s)
	}
	return out
}

// The states a search ends on: each line holding what was searched for, the cursor at each place it is found and at the end, and the line it
// began on when nothing is found
func (e *editing) ended(s *edit) []*edit {
	search := s.search
	pattern := string(search.pattern)
	first := s.cloneOn([]rune(search.orig))
	first.search = nil
	out := []*edit{first}
	for _, text := range e.holding(pattern, search.orig) {
		if !strings.Contains(text, pattern) {
			continue
		}
		runes := []rune(text)
		places := []int{len(runes)}
		for at := 0; at <= len(runes)-len(search.pattern); at++ {
			if pattern != "" && string(runes[at:at+len(search.pattern)]) == pattern {
				places = append(places, at)
			}
		}
		if !e.fan(len(places)) {
			break
		}
		for _, at := range places {
			t := s.cloneOn(slices.Clone(runes))
			t.search, t.at, t.moved = nil, at, true
			if search.prompt {
				t.lastSearch = pattern
			}
			out = append(out, t)
		}
	}
	return out
}

// Reads a key of an interactive search: a character grows what is searched for, a rubout shrinks it, C-g gives up, Enter takes the line
// found, and any other key ends the search on it and then acts
func (e *editing) searchKey(s *edit, k key) []step {
	search := s.search
	if k.kind == plainKey {
		switch r := k.r; {
		case r == 0x07:
			s.search = nil
			s.set(search.orig)
			return one(s)
		case r == 0x7f || r == 0x08:
			if len(search.pattern) > 0 {
				search.pattern = search.pattern[:len(search.pattern)-1]
			}
			return one(s)
		case r == 0x12 || r == 0x13:
			return one(s)
		case r == '\r' && !search.prompt:
			var out []step
			for _, t := range e.ended(s) {
				out = append(out, e.accept(t))
			}
			return out
		case r == '\r' || r == '\n':
			return steps(e.ended(s))
		case !unicode.IsControl(r) || r == '\t':
			search.pattern = append(search.pattern, r)
			return one(s)
		}
	}
	if search.prompt {
		// Other keys edit the prompt of the search, which the reading does not follow
		e.out.lost = true
	}
	if k.kind == escapeKey {
		return steps(e.ended(s))
	}
	var out []step
	for _, t := range e.ended(s) {
		out = append(out, e.apply(t, k)...)
	}
	return out
}

// A completion: the word before the cursor finished as each file whose name starts with it, a / after a folder or a blank after a unique
// match, the quote it opened closed first, and left as it is when nothing matches. A word a completion of a process id, a process name, a
// unit, a package, a variable or a home may finish as one of icebath's names is finished as that name too, and the floor reads the line it
// makes
func (e *editing) complete(s *edit) []step {
	word := s.wordBefore()
	out := one(s)
	endings := []string{"*", "* ", "*/"}
	for _, quote := range []string{"'", `"`} {
		if strings.Count(word, quote)%2 == 1 {
			endings = append(endings, quote+"*", quote+"* ", quote+"*/")
		}
	}
	for _, ending := range endings {
		t := s.clone()
		t.insert([]rune(ending))
		out = append(out, step{s: t})
	}
	prefix := strings.ToLower(strings.TrimLeft(word, `'"`))
	start := s.wordStart()
	for _, name := range e.around.completions {
		// A variable finishes a word that starts with $, a home one that starts with ~, and nothing else finishes either
		sigil := func(text string) byte {
			if text != "" && (text[0] == '$' || text[0] == '~') {
				return text[0]
			}
			return 0
		}
		if sigil(name) != sigil(prefix) || !strings.HasPrefix(strings.ToLower(name), prefix) {
			continue
		}
		for _, ending := range []string{"", " "} {
			t := s.clone()
			t.line = slices.Concat(t.line[:start], []rune(name+ending), t.line[t.at:])
			t.at = start + len([]rune(name+ending))
			out = append(out, step{s: t})
		}
	}
	return out
}

// An undo or a revert: the line as it stood at any time since it began
func (e *editing) undo(s *edit) []step {
	if e.seenFull {
		e.out.lost = true
	}
	out := one(s)
	if !e.fan(len(e.seen)) {
		return out
	}
	for _, text := range e.seen {
		t := s.cloneOn([]rune(text))
		if t.mode == viCommand {
			t.at = max(len(t.line)-1, 0)
		}
		out = append(out, step{s: t})
	}
	return out
}

// yank-last-arg and yank-nth-arg: the word of a line of the history at the cursor, its last for nth < 0. A repeat of yank-last-arg reaches
// a line further back, which any line may be
func (e *editing) lastArgument(s *edit, nth int) []step {
	e.out.recalled = true
	out := one(s)
	var words []string
	added := map[string]bool{}
	for _, text := range e.recallable() {
		fields := strings.Fields(text)
		at := nth
		if nth < 0 {
			at = len(fields) - 1
		}
		if at < 0 || at >= len(fields) || added[fields[at]] {
			continue
		}
		words, added[fields[at]] = append(words, fields[at]), true
	}
	if !e.fan(len(words)) {
		return out
	}
	for _, word := range words {
		t := s.clone()
		t.insert([]rune(word))
		out = append(out, step{s: t})
	}
	return out
}

// Reads a key in vi insert mode: typed runes go in, ESC goes to command mode and a meta key there reads its rune as a command, the control
// keys readline's vi insert keymap binds act as in emacs-style editing, and every other control key goes in as it is
func (e *editing) viInsertKey(s *edit, k key) []step {
	killedBefore := s.killed
	s.killed, s.yank = 0, [2]int{-1, -1}
	switch k.kind {
	case textKey:
		e.typeRun(s, k.raw)
		return one(s)
	case escapeKey:
		e.toCommand(s)
		return one(s)
	case metaKey:
		e.toCommand(s)
		return e.viCommandKey(s, key{kind: plainKey, r: k.r, raw: k.raw[1:], end: k.end})
	case csiKey, ss3Key:
		return e.sequence(s, k, 1, killedBefore)
	}
	switch r := k.r; r {
	case 0x04:
		if len(s.line) == 0 {
			return e.plain(s, k, 1, killedBefore)
		}
		// readline's vi-eof-maybe accepts a line that is not empty, zsh's list-choices leaves it
		return []step{e.accept(s.clone()), {s: s}}
	case 0x03, 0x08, 0x7f, 0x09, 0x0a, 0x0d, 0x12, 0x13, 0x14, 0x16, 0x19, 0x1a, 0x1c, 0x1f, 0x0c:
		return e.plain(s, k, 1, killedBefore)
	case 0x15:
		s.kill(0, s.at, -1, killedBefore)
	case 0x17:
		// readline's vi-unix-word-rubout, zsh's vi-backward-kill-word
		word := s.clone()
		word.kill(word.viWordBack(word.at, false), word.at, -1, killedBefore)
		s.kill(s.unixWordBack(s.at), s.at, -1, killedBefore)
		return []step{{s: s}, {s: word}}
	case 0x0e, 0x10:
		// readline's vi insert keymap completes from a menu on C-n and C-p, fish recalls the history, and other editors type them
		literal := s.clone()
		literal.insert([]rune{r})
		return slices.Concat(e.complete(s.clone()), e.recall(s.clone(), r == 0x10), []step{{s: literal}})
	default:
		s.insert([]rune{r})
	}
	return one(s)
}

// Leaves vi insert mode for command mode, the cursor back on the last rune typed, and ends the change being made
func (e *editing) toCommand(s *edit) {
	s.mode, s.over = viCommand, false
	if s.at > 0 {
		s.at--
	}
	if s.making && s.op == 0 && s.prefix == 0 {
		s.made = append(s.made, key{kind: escapeKey, r: 0x1b, raw: []rune{0x1b}})
		s.change, s.made, s.making = s.made, nil, false
	}
}

// Enters vi insert mode at the place
func (s *edit) toInsert(at int) {
	s.mode, s.at = viInsert, min(max(at, 0), len(s.line))
}

// Character classes of vi's words: blanks, letters digits and _, and the rest
func viClass(r rune, big bool) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case big || unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
		return 1
	}
	return 2
}

// Where the next vi word starts, a WORD of non-blanks for big
func (s *edit) viWordForward(at int, big bool) int {
	if at >= len(s.line) {
		return len(s.line)
	}
	class := viClass(s.line[at], big)
	for at < len(s.line) && class != 0 && viClass(s.line[at], big) == class {
		at++
	}
	for at < len(s.line) && viClass(s.line[at], big) == 0 {
		at++
	}
	return at
}

// Where the vi word before the cursor starts
func (s *edit) viWordBack(at int, big bool) int {
	for at > 0 && viClass(s.line[at-1], big) == 0 {
		at--
	}
	if at == 0 {
		return 0
	}
	class := viClass(s.line[at-1], big)
	for at > 0 && viClass(s.line[at-1], big) == class {
		at--
	}
	return at
}

// Where the vi word at or after the cursor ends, its last rune
func (s *edit) viWordEnd(at int, big bool) int {
	at++
	for at < len(s.line) && viClass(s.line[at], big) == 0 {
		at++
	}
	if at >= len(s.line) {
		return max(len(s.line)-1, 0)
	}
	class := viClass(s.line[at], big)
	for at+1 < len(s.line) && viClass(s.line[at+1], big) == class {
		at++
	}
	return at
}

// Where a vi motion takes the cursor from the state, repeated count times, whether the rune it lands on is part of what an operator takes,
// and whether the key is a motion at all
func (e *editing) viMotion(s *edit, r rune, count int, operator byte) (int, bool, bool) {
	at, n := s.at, len(s.line)
	switch r {
	case 'h', 0x08, 0x7f:
		return max(at-count, 0), false, true
	case 'l', ' ':
		return min(at+count, n), false, true
	case '0':
		return 0, false, true
	case '^':
		i := 0
		for i < n && unicode.IsSpace(s.line[i]) {
			i++
		}
		return i, false, true
	case '$':
		return max(n-1, 0), true, true
	case '|':
		return min(count-1, max(n-1, 0)), false, true
	case 'w', 'W':
		big := r == 'W'
		if operator == 'c' && at < n && viClass(s.line[at], big) != 0 {
			// cw changes to the end of the word, as ce does
			for range count {
				at = s.viWordEnd(at, big)
			}
			return at, true, true
		}
		for range count {
			at = s.viWordForward(at, big)
		}
		return at, false, true
	case 'b', 'B':
		for range count {
			at = s.viWordBack(at, r == 'B')
		}
		return at, false, true
	case 'e', 'E':
		for range count {
			at = s.viWordEnd(at, r == 'E')
		}
		return at, true, true
	case ';', ',':
		if s.find[0] == 0 {
			return at, false, true
		}
		kind := byte(s.find[0])
		if r == ',' {
			kind = map[byte]byte{'f': 'F', 'F': 'f', 't': 'T', 'T': 't'}[kind]
		}
		return s.viFind(kind, s.find[1], count)
	case '%':
		pairs := map[rune]rune{'(': ')', '[': ']', '{': '}', ')': '(', ']': '[', '}': '{'}
		for i := at; i < n; i++ {
			partner, ok := pairs[s.line[i]]
			if !ok {
				continue
			}
			forward := strings.ContainsRune("([{", s.line[i])
			level := 0
			for j := i; j >= 0 && j < n; {
				switch s.line[j] {
				case s.line[i]:
					level++
				case partner:
					level--
				}
				if level == 0 {
					return j, true, true
				}
				if forward {
					j++
				} else {
					j--
				}
			}
			return at, false, true
		}
		return at, false, true
	}
	return at, false, false
}

// Where a vi character search lands: f and t forward onto or before the rune, F and T backward onto or after it
func (s *edit) viFind(kind byte, r rune, count int) (int, bool, bool) {
	t := *s
	forward := kind == 'f' || kind == 't'
	if kind == 't' && t.at+1 < len(t.line) && t.line[t.at+1] == r {
		t.at++
	}
	if kind == 'T' && t.at > 0 && t.line[t.at-1] == r {
		t.at--
	}
	if !t.charSearch(r, forward, count) {
		return s.at, false, true
	}
	switch kind {
	case 't':
		return t.at - 1, true, true
	case 'T':
		return t.at + 1, false, true
	}
	return t.at, forward, true
}

// Keeps the cursor on the line in vi command mode, on its last rune at most
func (s *edit) viClamp() {
	s.at = min(max(s.at, 0), max(len(s.line)-1, 0))
}

// Starts the record of a change . repeats, with the count it was given
func (s *edit) beginChange(count int, k key) {
	s.making, s.made = true, nil
	if count > 1 {
		for _, r := range strconv.Itoa(count) {
			s.made = append(s.made, key{kind: plainKey, r: r, raw: []rune{r}})
		}
	}
	s.made = append(s.made, k)
}

// Ends the record of a change made in command mode
func (s *edit) endChange() {
	if s.making && s.mode == viCommand && s.op == 0 && s.prefix == 0 {
		s.change, s.made, s.making = s.made, nil, false
	}
}

// Reads a key in vi command mode, as readline's vi movement keymap and zsh's vicmd bind it
func (e *editing) viCommandKey(s *edit, k key) []step {
	if k.kind == textKey {
		return e.run(one(s), runesOf(k))
	}
	killedBefore := s.killed
	s.killed, s.yank = 0, [2]int{-1, -1}
	if s.prefix != 0 {
		prefix := s.prefix
		s.prefix = 0
		if k.kind != plainKey {
			// ESC or any other key that is no character gives the command up
			s.op, s.count, s.counting = 0, 0, false
			s.making, s.made = false, nil
			return one(s)
		}
		count := max(s.count, 1)
		s.count, s.counting = 0, false
		switch prefix {
		case 'r':
			if s.at+count <= len(s.line) && k.kind == plainKey {
				for i := range count {
					s.line[s.at+i] = k.r
				}
				s.at += count - 1
			}
		case 'f', 'F', 't', 'T':
			s.find = [2]rune{rune(prefix), k.r}
			to, inclusive, _ := s.viFind(prefix, k.r, count)
			if s.op != 0 {
				return e.viOperate(s, to, inclusive, killedBefore)
			}
			s.at = to
		}
		s.endChange()
		s.viClamp()
		return one(s)
	}
	switch k.kind {
	case escapeKey, metaKey:
		// ESC gives up a command waiting for its motion or count, and the rune after it is a command of its own
		if s.op != 0 {
			s.making, s.made = false, nil
		}
		s.op, s.count, s.counting = 0, 0, false
		if k.kind == escapeKey {
			return one(s)
		}
		return e.viCommandKey(s, key{kind: plainKey, r: k.r, raw: k.raw[1:], end: k.end})
	case csiKey, ss3Key:
		switch k.r {
		case 'A', 'B':
			return e.recall(s, k.r == 'A')
		case 'C':
			s.at = min(s.at+1, max(len(s.line)-1, 0))
			return one(s)
		case 'D':
			s.at = max(s.at-1, 0)
			return one(s)
		case 'H':
			s.at = 0
			return one(s)
		case 'F':
			s.viClamp()
			s.at = max(len(s.line)-1, 0)
			return one(s)
		}
		if k.kind == csiKey && strings.HasPrefix(k.params, "3") && k.r == '~' {
			return e.viCommandKey(s, key{kind: plainKey, r: 'x', raw: []rune{'x'}, end: k.end})
		}
		return e.sequence(s, k, 1, killedBefore)
	}
	r := k.r
	// A count: 1 to 9 start one, any digit goes on with it
	if r >= '1' && r <= '9' || r == '0' && s.counting {
		if !s.counting {
			s.count = 0
		}
		s.count, s.counting = s.count*10+int(r-'0'), true
		if s.count > maxRepeat {
			e.out.lost = true
			s.count = maxRepeat
		}
		return one(s)
	}
	count := max(s.count, 1)
	s.count, s.counting = 0, false
	if s.op != 0 {
		total := count * max(s.opCount, 1)
		if byte(r) == s.op && r < 0x80 {
			// dd, cc and yy act on the whole line
			return e.viOperateRange(s, 0, len(s.line), killedBefore)
		}
		switch r {
		case 'f', 'F', 't', 'T':
			s.prefix, s.count = byte(r), total
			return one(s)
		}
		to, inclusive, ok := e.viMotion(s, r, total, s.op)
		if !ok {
			s.op = 0
			s.making, s.made = false, nil
			return one(s)
		}
		return e.viOperate(s, to, inclusive, killedBefore)
	}
	switch r {
	case 'x', 'X', 'D', 'C', 's', 'S', 'r', 'R', '~', 'p', 'P', 'd', 'c', 'y', 'i', 'a', 'I', 'A':
		if r != 'y' {
			s.beginChange(count, k)
		}
	}
	switch r {
	case 'h', 0x08, 0x7f, 'l', ' ', '0', '^', '$', '|', 'w', 'W', 'b', 'B', 'e', 'E', ';', ',', '%':
		to, _, _ := e.viMotion(s, r, count, 0)
		s.at = to
		s.viClamp()
	case 'f', 'F', 't', 'T', 'r':
		s.prefix, s.count = byte(r), count
	case 'd', 'c', 'y':
		s.op, s.opCount = byte(r), count
	case 'x':
		if len(s.line) > 0 {
			s.kill(s.at, min(s.at+count, len(s.line)), 1, 0)
		}
		s.viClamp()
	case 'X':
		s.kill(max(s.at-count, 0), s.at, -1, 0)
		s.viClamp()
	case 'D':
		s.kill(s.at, len(s.line), 1, 0)
		s.viClamp()
	case 'C':
		s.kill(s.at, len(s.line), 1, 0)
		s.toInsert(s.at)
	case 's':
		s.kill(s.at, min(s.at+count, len(s.line)), 1, 0)
		s.toInsert(s.at)
	case 'S':
		s.kill(0, len(s.line), 1, 0)
		s.toInsert(0)
	case 'Y':
		s.save(string(s.line), 1, 0)
	case 'R':
		s.toInsert(s.at)
		s.over = true
	case '~':
		for range count {
			if s.at < len(s.line) {
				r := s.line[s.at]
				if unicode.IsUpper(r) {
					s.line[s.at] = unicode.ToLower(r)
				} else {
					s.line[s.at] = unicode.ToUpper(r)
				}
				s.at++
			}
		}
		s.viClamp()
	case 'p', 'P':
		if len(s.ring) == 0 {
			if e.around.dropped {
				e.out.lost = true
			}
			break
		}
		if r == 'p' && len(s.line) > 0 {
			s.at++
		}
		put := []rune(s.ring[0])
		for range count {
			if s.clipped {
				break
			}
			s.insert(put)
		}
		s.at--
		s.viClamp()
	case 'u', 'U':
		s.endChange()
		return e.undo(s)
	case '.':
		if len(s.change) == 0 {
			return one(s)
		}
		keys := slices.Clone(s.change)
		var out []step
		for _, st := range e.replay(s, keys) {
			st.s.making, st.s.made, st.s.change = false, nil, keys
			out = append(out, st)
		}
		return out
	case 'i':
		s.toInsert(s.at)
	case 'a':
		s.toInsert(s.at + 1)
	case 'I':
		s.toInsert(0)
	case 'A':
		s.toInsert(len(s.line))
	case '#':
		s.at = 0
		s.insert([]rune("#"))
		return []step{e.accept(s)}
	case '\r', '\n':
		return []step{e.accept(s)}
	case 'j', '+', 0x0e:
		return e.recall(s, false)
	case 'k', '-', 0x10:
		return e.recall(s, true)
	case 'G':
		return e.recall(s, true)
	case '/', '?':
		s.search = &searching{orig: string(s.line), prompt: true}
		e.out.recalled = true
	case 'n', 'N':
		if s.lastSearch == "" {
			return one(s)
		}
		s.search = &searching{orig: string(s.line), pattern: []rune(s.lastSearch), prompt: true}
		e.out.recalled = true
		return steps(e.ended(s))
	case '*', '\\', 0x09:
		out := e.complete(s)
		for _, st := range out {
			if r == '*' {
				st.s.toInsert(st.s.at)
			}
		}
		return out
	case '=':
	case 'v', '@':
		// An editor opened on the line, or a macro an alias names, which the reading can't see
		e.out.lost = true
	case 0x03, 0x04, 0x0c, 0x12, 0x13, 0x14, 0x16, 0x19, 0x1f:
		return e.plain(s, k, count, killedBefore)
	case 0x05:
		// vi-command C-e is emacs-editing-mode
		s.mode = emacsMode
	case 0x15:
		s.kill(0, s.at, -1, killedBefore)
	case 0x17:
		s.kill(s.unixWordBack(s.at), s.at, -1, killedBefore)
	}
	s.endChange()
	return one(s)
}

// Applies the operator waiting to the text from the cursor to where a motion took it
func (e *editing) viOperate(s *edit, to int, inclusive bool, killedBefore int) []step {
	from := s.at
	if to < from {
		from, to = to, from
	} else if inclusive {
		to++
	}
	return e.viOperateRange(s, from, min(to, len(s.line)), killedBefore)
}

// Applies the operator waiting to the text from one place to another: d deletes it, c deletes it and goes to insert mode, y copies it
func (e *editing) viOperateRange(s *edit, from, to, killedBefore int) []step {
	op := s.op
	s.op, s.opCount = 0, 0
	switch op {
	case 'd':
		s.kill(from, to, 1, killedBefore)
		s.viClamp()
	case 'c':
		s.kill(from, to, 1, killedBefore)
		s.toInsert(from)
	case 'y':
		s.save(string(s.line[from:to]), 1, killedBefore)
		s.at = from
		s.viClamp()
	}
	s.endChange()
	return one(s)
}

// Does what a binding does in the state: types its macro, runs its function, or runs its command, which may leave anything on the line
func (e *editing) action(s *edit, b binding, keys []key) []step {
	switch {
	case b.macro != nil:
		return e.replay(s.clone(), keysOf(b.macro, 0, -1, false))
	case b.command != "":
		// bind -x runs the command with the line in READLINE_LINE, which it may change to anything
		e.out.lost = true
		t := s.clone()
		t.ran = e.intern(t.ran, b.command, e.fresh)
		e.remember(b.command)
		return one(t)
	}
	return e.function(s.clone(), b.function, keys)
}

// Keys whose emacs-style reading does what the readline function or zle widget of the name does
var functionKeys = map[string]string{
	"beginning-of-line": "\x01", "end-of-line": "\x05", "forward-char": "\x06", "backward-char": "\x02", "forward-word": "\x1bf",
	"backward-word": "\x1bb", "shell-forward-word": "\x1bf", "shell-backward-word": "\x1bb", "emacs-forward-word": "\x1bf",
	"emacs-backward-word": "\x1bb", "clear-screen": "\x0c", "accept-line": "\r", "previous-history": "\x10", "next-history": "\x0e",
	"up-history": "\x10", "down-history": "\x0e", "up-line-or-history": "\x10", "down-line-or-history": "\x0e",
	"up-line-or-search": "\x10", "down-line-or-search": "\x0e", "up-line-or-beginning-search": "\x10", "down-line-or-beginning-search": "\x0e",
	"history-search-backward": "\x10", "history-search-forward": "\x0e", "history-substring-search-backward": "\x10",
	"history-substring-search-forward": "\x0e", "history-beginning-search-backward": "\x10", "history-beginning-search-forward": "\x0e",
	"beginning-of-history": "\x1b<", "end-of-history": "\x1b>", "beginning-of-buffer-or-history": "\x1b<", "end-of-buffer-or-history": "\x1b>",
	"reverse-search-history": "\x12", "history-incremental-search-backward": "\x12", "history-incremental-pattern-search-backward": "\x12",
	"non-incremental-reverse-search-history": "\x1bp", "non-incremental-forward-search-history": "\x1bn", "yank-nth-arg": "\x1b\x19",
	"yank-last-arg": "\x1b.", "insert-last-argument": "\x1b.", "insert-last-word": "\x1b.", "operate-and-get-next": "\x0f",
	"accept-line-and-down-history": "\x0f", "history-expand-line": "\x1b^", "expand-history": "\x1b^", "shell-expand-line": "\x1b\x05",
	"delete-char": "\x04", "backward-delete-char": "\x7f", "vi-backward-delete-char": "\x7f", "transpose-chars": "\x14",
	"transpose-words": "\x1bt", "upcase-word": "\x1bu", "up-case-word": "\x1bu", "downcase-word": "\x1bl", "down-case-word": "\x1bl",
	"capitalize-word": "\x1bc", "kill-line": "\x0b", "backward-kill-line": "\x18\x7f", "kill-word": "\x1bd", "backward-kill-word": "\x1b\x7f",
	"shell-kill-word": "\x1bd", "shell-backward-kill-word": "\x1b\x7f", "delete-horizontal-space": "\x1b\\", "yank": "\x19", "yank-pop": "\x1by",
	"complete": "\t", "menu-complete": "\t", "menu-complete-backward": "\t", "complete-filename": "\t", "complete-username": "\t",
	"complete-variable": "\t", "complete-hostname": "\t", "complete-command": "\t", "glob-complete-word": "\t", "glob-expand-word": "\t",
	"expand-or-complete": "\t", "complete-word": "\t", "expand-or-complete-prefix": "\t", "menu-expand-or-complete": "\t",
	"insert-completions": "\x1b*", "delete-char-or-list": "\x04", "start-kbd-macro": "\x18(", "end-kbd-macro": "\x18)", "call-last-kbd-macro": "\x18e", "abort": "\x07", "send-break": "\x07",
	"undo": "\x1f", "revert-line": "\x1br", "set-mark": "\x00", "set-mark-command": "\x00", "exchange-point-and-mark": "\x18\x18",
	"character-search": "\x1d", "character-search-backward": "\x1b\x1d", "insert-comment": "\x1b#", "pound-insert": "\x1b#",
	"self-insert-unmeta": "", "redraw-current-line": "", "possible-completions": "", "list-choices": "", "possible-filename-completions": "",
	"possible-username-completions": "", "possible-variable-completions": "", "possible-hostname-completions": "",
	"possible-command-completions": "", "glob-list-expansions": "", "print-last-kbd-macro": "", "display-shell-version": "",
	"dump-functions": "", "dump-variables": "", "dump-macros": "", "skip-csi-sequence": "", "redisplay": "", "tilde-expand": "",
	"beep": "", "undefined-key": "", "clear-display": "",
}

// Runs a readline function or zle widget of the name in the state, the reading lost for one it can't follow
func (e *editing) function(s *edit, name string, keys []key) []step {
	killedBefore := s.killed
	switch name {
	case "self-insert":
		if len(keys) > 0 {
			raw := keys[len(keys)-1].raw
			s.insert(raw[len(raw)-1:])
		}
		return one(s)
	case "tab-insert":
		s.insert([]rune{'\t'})
		return one(s)
	case "quoted-insert":
		s.prefix = 'v'
		return one(s)
	case "kill-whole-line", "kill-buffer":
		s.kill(0, len(s.line), -1, killedBefore)
		return one(s)
	case "unix-line-discard":
		s.kill(0, s.at, -1, killedBefore)
		return one(s)
	case "unix-word-rubout":
		s.kill(s.unixWordBack(s.at), s.at, -1, killedBefore)
		return one(s)
	case "unix-filename-rubout":
		s.kill(s.filenameBack(s.at), s.at, -1, killedBefore)
		return one(s)
	case "vi-unix-word-rubout", "vi-backward-kill-word":
		s.kill(s.viWordBack(s.at, false), s.at, -1, killedBefore)
		return one(s)
	case "kill-region":
		s.kill(s.mark, s.at, 1, killedBefore)
		return one(s)
	case "copy-region-as-kill":
		from, to := min(max(s.mark, 0), len(s.line)), s.at
		if from > to {
			from, to = to, from
		}
		s.save(string(s.line[from:to]), 1, killedBefore)
		return one(s)
	case "copy-backward-word":
		s.save(string(s.line[s.wordBack(s.at):s.at]), -1, killedBefore)
		return one(s)
	case "copy-forward-word":
		s.save(string(s.line[s.at:s.wordForward(s.at)]), 1, killedBefore)
		return one(s)
	case "overwrite-mode":
		s.over = !s.over
		return one(s)
	case "emacs-editing-mode":
		s.mode = emacsMode
		return one(s)
	case "vi-editing-mode", "vi-insertion-mode", "vi-insert", "vi-add-next":
		if name == "vi-add-next" {
			s.at = min(s.at+1, len(s.line))
		}
		s.mode = viInsert
		return one(s)
	case "vi-movement-mode", "vi-cmd-mode":
		e.toCommand(s)
		return one(s)
	case "magic-space":
		out := e.expandLine(s, false)
		for _, st := range out {
			st.s.insert([]rune{' '})
		}
		return out
	case "alias-expand-line", "history-and-alias-expand-line":
		return e.expandLine(s, true)
	case "dynamic-complete-history", "dabbrev-expand":
		// The word before the cursor finished as any word of the history that starts with it
		e.out.recalled = true
		out := one(s)
		start, word := s.wordStart(), s.wordBefore()
		added := map[string]bool{}
		for _, text := range e.holding(word) {
			for _, candidate := range strings.Fields(text) {
				if !strings.HasPrefix(candidate, word) || added[candidate] {
					continue
				}
				added[candidate] = true
				t := s.clone()
				t.line = slices.Concat(t.line[:start], []rune(candidate), t.line[t.at:])
				t.at = start + len([]rune(candidate))
				out = append(out, step{s: t})
			}
		}
		return out
	}
	text, ok := functionKeys[name]
	if !ok {
		// A function the reading can't follow, or a zle widget a line defined
		e.out.lost = true
		return one(s)
	}
	mode := s.mode
	s.mode = emacsMode
	out := e.run(one(s), keysOf([]rune(text), 0, -1, false))
	for _, st := range out {
		if st.s.mode == emacsMode {
			st.s.mode = mode
		}
	}
	return out
}

// The runes a key sequence stands for as readline writes it in an inputrc and a bind line and zsh writes it for bindkey: "\C-x", "\M-x",
// "\e", "^X", "^[", "\\", "\"", "\'", "\a" through "\v", "\nnn", "\xHH", or a key name such as Control-u or Meta-Rubout. false for one it
// can't read. carets: zsh's ^X counts
func keySequence(text string, carets bool) ([]rune, bool) {
	text = strings.TrimSpace(text)
	if len(text) >= 2 && (text[0] == '"' || text[0] == '\'') && text[len(text)-1] == text[0] {
		return unescaped(text[1:len(text)-1], carets), true
	}
	if strings.HasPrefix(text, "\\") || carets && strings.HasPrefix(text, "^") {
		return unescaped(text, carets), true
	}
	meta := false
	for _, prefix := range []string{"Meta-", "M-"} {
		if rest, ok := strings.CutPrefix(text, prefix); ok {
			meta, text = true, rest
		}
	}
	control := false
	for _, prefix := range []string{"Control-", "C-"} {
		if rest, ok := strings.CutPrefix(text, prefix); ok {
			control, text = true, rest
		}
	}
	var r rune
	switch strings.ToLower(text) {
	case "rubout", "del":
		r = 0x7f
	case "escape", "esc":
		r = 0x1b
	case "newline", "lfd":
		r = '\n'
	case "return", "ret":
		r = '\r'
	case "space", "spc":
		r = ' '
	case "tab":
		r = '\t'
	default:
		runes := []rune(text)
		if len(runes) != 1 {
			return nil, false
		}
		r = runes[0]
	}
	if control {
		r = unicode.ToUpper(r) & 0x1f
	}
	if meta {
		return []rune{0x1b, r}, true
	}
	return []rune{r}, true
}

// The runes of text with the escapes of readline's key sequences and macros put in, and zsh's ^X too when carets is set
func unescaped(text string, carets bool) []rune {
	var out []rune
	runes := []rune(text)
	control, meta := false, false
	put := func(r rune) {
		if control {
			if r == '?' {
				r = 0x7f
			} else {
				r = unicode.ToUpper(r) & 0x1f
			}
		}
		if meta {
			out = append(out, 0x1b)
		}
		out = append(out, r)
		control, meta = false, false
	}
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if carets && c == '^' && i+1 < len(runes) {
			i++
			control = true
			put(runes[i])
			continue
		}
		if c != '\\' || i+1 >= len(runes) {
			put(c)
			continue
		}
		i++
		switch n := runes[i]; {
		case n == 'C' && i+1 < len(runes) && runes[i+1] == '-':
			control, i = true, i+1
		case n == 'M' && i+1 < len(runes) && runes[i+1] == '-':
			meta, i = true, i+1
		case n == 'e' || n == 'E':
			put(0x1b)
		case n == 'a':
			put(0x07)
		case n == 'b':
			put(0x08)
		case n == 'd':
			put(0x7f)
		case n == 'f':
			put(0x0c)
		case n == 'n':
			put('\n')
		case n == 'r':
			put('\r')
		case n == 't':
			put('\t')
		case n == 'v':
			put(0x0b)
		case n >= '0' && n <= '7':
			value, j := 0, i
			for ; j < len(runes) && j < i+3 && runes[j] >= '0' && runes[j] <= '7'; j++ {
				value = value*8 + int(runes[j]-'0')
			}
			put(rune(value))
			i = j - 1
		case n == 'x':
			value, j := 0, i+1
			for ; j < len(runes) && j < i+3 && strings.ContainsRune("0123456789abcdefABCDEF", runes[j]); j++ {
				d, _ := strconv.ParseInt(string(runes[j]), 16, 32)
				value = value*16 + int(d)
			}
			put(rune(value))
			i = j - 1
		default:
			put(n)
		}
	}
	return out
}

// Records the bindings of an inputrc's text in the keymap given, the keymap a set line names taking over: macros, functions and bind -x
// commands, a binding the floor can't read making every key lost, and $include, which the text given already holds
func (e *editing) bindAll(text string, keymap int) {
	for _, line := range strings.Split(text, "\n") {
		keymap = e.bindLine(strings.TrimSpace(line), keymap, false)
	}
}

// Records one binding line of an inputrc or a bind argument, in the keymap given, the keymap after it
func (e *editing) bindLine(line string, keymap int, command bool) int {
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "$") {
		return keymap
	}
	if rest, ok := strings.CutPrefix(line, "set "); ok {
		fields := strings.Fields(rest)
		if len(fields) == 2 {
			switch strings.ToLower(fields[0]) {
			case "keymap":
				return keymapOf(fields[1])
			case "editing-mode":
				return keymapOf(fields[1])
			}
		}
		return keymap
	}
	at := bindingColon(line)
	if at < 0 {
		return keymap
	}
	sequence, ok := keySequence(line[:at], false)
	if !ok || len(sequence) == 0 {
		e.out.lost = true
		return keymap
	}
	value := strings.TrimSpace(line[at+1:])
	b := binding{keymap: keymap}
	switch {
	case command:
		b.command = value
	case strings.HasPrefix(value, `"`) || strings.HasPrefix(value, `'`):
		if len(value) < 2 || value[len(value)-1] != value[0] {
			e.out.lost = true
			return keymap
		}
		b.macro = unescaped(value[1:len(value)-1], false)
		if b.macro == nil {
			b.macro = []rune{}
		}
	default:
		b.function = strings.Fields(value + " ")[0]
	}
	e.setBinding(sequence, b)
	return keymap
}

// The keymap a readline keymap or editing mode name stands for
func keymapOf(name string) int {
	switch strings.ToLower(name) {
	case "vi", "vi-command", "vi-move", "vicmd":
		return viCommand
	case "vi-insert", "viins":
		return viInsert
	}
	return emacsMode
}

// Where the colon after the key sequence of a binding line is, outside its quotes, -1 when it has none
func bindingColon(line string) int {
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\' && quote != 0:
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ':':
			return i
		case c == ' ' && i > 0:
			return -1
		}
	}
	return -1
}

// Records a binding of the sequence in its keymap, and every proper start of it
func (e *editing) setBinding(sequence []rune, b binding) {
	text := string(sequence)
	if e.bindings[text] == nil {
		e.bindings[text] = map[int]binding{}
	}
	e.bindings[text][b.keymap] = b
	if typable(sequence[0]) {
		e.typedStarts[sequence[0]] = true
	}
	for i := 1; i < len(sequence); i++ {
		e.starts[string(sequence[:i])] = true
	}
}

// Takes the binding of the sequence off in the keymap
func (e *editing) unbind(sequence []rune, keymap int) {
	delete(e.bindings[string(sequence)], keymap)
	if len(e.bindings[string(sequence)]) == 0 {
		delete(e.bindings, string(sequence))
	}
}

// Commands of a line and their words with the quotes the shell takes off taken off, split where a command ends outside quotes, the
// assignments and keywords before each left out
func commandWords(text string) [][]string {
	var out [][]string
	var segment strings.Builder
	flush := func() {
		raw := segment.String()
		segment.Reset()
		words, err := strs.Shell(raw)
		if err != nil {
			words = strings.Fields(raw)
		}
		for len(words) > 0 && (strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "-") ||
			slices.Contains([]string{"then", "do", "else", "elif", "if", "while", "until", "!", "time", "builtin", "command", "sudo", "nohup",
				"$"}, words[0])) {
			words = words[1:]
		}
		if len(words) > 0 {
			out = append(out, words)
		}
	}
	quote := rune(0)
	escaped := false
	for _, r := range text {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case strings.ContainsRune(";&|(){}`\n", r):
			flush()
			continue
		}
		segment.WriteRune(r)
	}
	flush()
	return out
}

// What a line that runs fc, r, Invoke-History, history, alias, bind, bindkey, zle, stty, exit or another shell does to the lines that run,
// to the history and to the keys: a line of the history run again with each old=new put in, which it answers, an editor opened on one, a
// file read into the history, an alias kept, a key bound, keys read some way the floor can't follow from then on, or the lines after it run
// by another program
func (e *editing) commands(text string) []string {
	var runs []string
	for _, words := range commandWords(text) {
		name := strings.ToLower(words[0][strings.LastIndexAny(words[0], `/\`)+1:])
		args := words[1:]
		switch name {
		case "fc", "r", "invoke-history", "ihy":
			e.out.recalled = true
			again := name != "fc"
			listed := false
			var pairs [][2]string
			for i, arg := range args {
				switch {
				case arg == "-s":
					again = true
				case arg == "-e" && i+1 < len(args) && args[i+1] == "-":
					again = true
				case arg == "-l" || strings.HasPrefix(arg, "-l") && name == "fc":
					listed = true
				case (arg == "-R" || arg == "-I" || arg == "-A" || arg == "-W" || arg == "-p" || arg == "-P") && i+1 < len(args):
					e.out.historyFiles = append(e.out.historyFiles, args[i+1])
					listed = true
				case strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-"):
					old, replacement, _ := strings.Cut(arg, "=")
					pairs = append(pairs, [2]string{old, replacement})
				}
			}
			switch {
			case listed:
				continue
			case !again:
				// fc with no -s opens an editor on the lines, which the rest of the text drives
				e.out.lost = true
				continue
			}
			for _, line := range e.holding(firstPattern(pairs)) {
				for _, all := range []bool{true, false} {
					changed := line
					for _, pair := range pairs {
						if pair[0] == "" {
							continue
						}
						if all {
							changed = strings.ReplaceAll(changed, pair[0], pair[1])
						} else {
							changed = strings.Replace(changed, pair[0], pair[1], 1)
						}
					}
					if !slices.Contains(runs, changed) {
						runs = append(runs, changed)
					}
				}
			}
		case "history":
			for i, arg := range args {
				switch {
				case arg == "-s" || arg == "merge":
					e.out.recalled = true
					if arg == "-s" {
						e.remember(strings.Join(args[i+1:], " "))
					}
				case strings.HasPrefix(arg, "-") && strings.ContainsAny(arg, "rn"):
					e.out.recalled = true
					if i+1 < len(args) {
						e.out.historyFiles = append(e.out.historyFiles, args[i+1])
					}
				}
			}
		case "add-history", "ahy":
			e.out.recalled = true
		case "alias":
			for _, word := range args {
				if alias, value, ok := strings.Cut(word, "="); ok && alias != "" && !strings.HasPrefix(alias, "-") {
					e.aliases[alias] = value
				}
			}
		case "bind":
			e.bindCommand(args)
		case "bindkey":
			e.bindkey(args)
		case "stty":
			if !e.stty(args) {
				// A terminal that reads its keys another way than the floor follows, such as raw or without its line discipline
				e.rebound = true
			}
		case "zle", "set-psreadlinekeyhandler", "remove-psreadlinekeyhandler":
			// Keys bound to widgets or scripts the floor can't read
			if name == "zle" && len(args) == 0 {
				continue
			}
			e.rebound = true
		case "exit", "logout", "exec", "su", "ssh", "telnet", "screen", "tmux", "fish", "bash", "zsh", "sh", "dash", "ksh", "pwsh",
			"powershell", "cmd":
			// The shell may end or hand the terminal to another program, so the lines after run where the floor can't be sure
			e.out.tainted = true
		}
	}
	return runs
}

// The text an fc or r substitution looks for first, so the lines of the loaded history that hold it are read too
func firstPattern(pairs [][2]string) string {
	if len(pairs) == 0 {
		return ""
	}
	return pairs[0][0]
}

// The special characters of a terminal's own line discipline, as stty names them, none for a character turned off, and the longest line a
// canonical terminal of this system keeps, past which it drops what is typed, 0 for none
type discipline struct {
	erase, kill, werase, lnext, intr, quit, susp, eof, eol, eol2 rune
	limit                                                        int
}

// A terminal's line discipline as it starts: ^? and ^H erase, ^U kill, ^W word erase, ^V the next character, ^C ^\ ^Z the line, ^D end of
// file, and the line limit of Linux's N_TTY, 4095, or the MAX_CANON of BSD and macOS, 1023
var standard = func() discipline {
	limit := 4095
	if runtime.GOOS != "linux" && runtime.GOOS != "android" {
		limit = 1023
	}
	return discipline{erase: 0x7f, kill: 0x15, werase: 0x17, lnext: 0x16, intr: 0x03, quit: 0x1c, susp: 0x1a, eof: 0x04, eol: -1, eol2: -1,
		limit: limit}
}()

// Records what stty does to the terminal of the process: its special characters, which readline binds to the editing they stand for, set
// again, sane and cooked setting them back, and what changes no key it reads. false for anything else, such as raw, -icanon or a device
// -F names, which the floor can't follow
func (e *editing) stty(args []string) bool {
	tty := standard
	if e.tty != nil {
		tty = *e.tty
	}
	readline := map[string]string{"erase": "backward-delete-char", "kill": "unix-line-discard", "werase": "unix-word-rubout",
		"lnext": "quoted-insert"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "echo", "-echo", "echoe", "-echoe", "echok", "-echok", "echoctl", "-echoctl", "echoke", "-echoke", "-a", "--all", "-g", "--save",
			"size", "speed", "onlcr", "-onlcr", "opost", "-opost", "tostop", "-tostop", "ixany", "-ixany", "imaxbel", "-imaxbel", "iutf8",
			"-iutf8":
			continue
		case "sane", "cooked":
			tty = standard
			continue
		case "rows", "cols", "columns", "line", "min", "time":
			i++
			continue
		case "-F", "--file", "-f":
			// Another terminal than the process's
			return true
		}
		field := map[string]*rune{"erase": &tty.erase, "kill": &tty.kill, "werase": &tty.werase, "lnext": &tty.lnext, "intr": &tty.intr,
			"quit": &tty.quit, "susp": &tty.susp, "eof": &tty.eof, "eol": &tty.eol, "eol2": &tty.eol2}[arg]
		if field == nil {
			switch arg {
			case "rprnt", "start", "stop", "discard", "dsusp", "swtch", "status", "flush":
				i++
				continue
			}
			return false
		}
		if i+1 >= len(args) {
			return false
		}
		i++
		value, ok := sttyChar(args[i])
		if !ok {
			return false
		}
		*field = value
		if function, bound := readline[arg]; bound && value >= 0 {
			for _, keymap := range []int{emacsMode, viInsert} {
				e.setBinding([]rune{value}, binding{keymap: keymap, function: function})
			}
		}
	}
	e.tty = &tty
	return true
}

// The character a stty value names: ^X, ^? or ^- and undef for none, a character as it is, or its number in decimal, octal or hex
func sttyChar(text string) (rune, bool) {
	switch {
	case text == "^-" || text == "undef" || text == "":
		return -1, true
	case text == "^?":
		return 0x7f, true
	case len(text) == 2 && text[0] == '^':
		return unicode.ToUpper(rune(text[1])) & 0x1f, true
	case len([]rune(text)) == 1:
		return []rune(text)[0], true
	}
	n, err := strconv.ParseInt(text, 0, 32)
	return rune(n), err == nil
}

// Records what bash's bind does: a binding of each argument in readline's syntax, -x with a command the key runs, -m with the keymap, -r
// removing one, and -f reading a file of them the floor can't see
func (e *editing) bindCommand(args []string) {
	keymap := emacsMode
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-m" && i+1 < len(args):
			keymap = keymapOf(args[i+1])
			i++
		case (arg == "-x" || arg == "-X") && i+1 < len(args):
			e.bindLine(args[i+1], keymap, true)
			i++
		case arg == "-r" && i+1 < len(args):
			if sequence, ok := keySequence(args[i+1], false); ok {
				e.unbind(sequence, keymap)
			}
			i++
		case arg == "-f" && i+1 < len(args):
			e.rebound = true
			i++
		case (arg == "-q" || arg == "-u") && i+1 < len(args):
			if arg == "-u" {
				e.rebound = true
			}
			i++
		case strings.HasPrefix(arg, "-"):
		case bindingColon(arg) < 0 && !strings.HasPrefix(strings.TrimSpace(arg), "set "):
			// fish's bind, a key and the commands it runs, which the floor can't read
			e.rebound = true
			return
		default:
			e.bindLine(arg, keymap, false)
		}
	}
}

// Records what zsh's bindkey does: -s binds a sequence to a string typed in its place, a widget name to what the widget does, -v and -e
// choose the mode the vi and emacs readings already follow, and -M the keymap
func (e *editing) bindkey(args []string) {
	keymap, macro := emacsMode, false
	var operands []string
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "-M" && i+1 < len(args):
			keymap = keymapOf(args[i+1])
			i++
		case arg == "-s":
			macro = true
		case arg == "-r":
			if i+1 < len(args) {
				if sequence, ok := keySequence(args[i+1], true); ok {
					e.unbind(sequence, keymap)
				}
			}
			return
		case strings.HasPrefix(arg, "-"):
			if strings.ContainsAny(arg, "AN") {
				e.rebound = true
			}
		default:
			operands = append(operands, arg)
		}
	}
	if len(operands) != 2 {
		if len(operands) > 2 {
			e.rebound = true
		}
		return
	}
	sequence, ok := keySequence(operands[0], true)
	if !ok || len(sequence) == 0 {
		e.rebound = true
		return
	}
	b := binding{keymap: keymap, function: operands[1]}
	if macro {
		b = binding{keymap: keymap, macro: unescaped(operands[1], true)}
	}
	e.setBinding(sequence, b)
}

// Texts bash, zsh and csh make of the line by history expansion, each event read as each line of the history it may name, as numbering
// and ignored lines the floor can't see may make any line the one: !!, !n, !-n, !string, !?string?, !#, !$, !^, !*, a word designator
// after :, the modifiers h t r e p q x s gs & g&, and ^old^new^. runs: the texts the line runs as. printed: the texts a :p only prints and
// keeps in the history, where a later recall finds them. designated: the line has an event, so a shell that expands it never runs it as
// written. None when the line has no expansion
func (e *editing) expansions(text string) (runs, printed []string, designated bool) {
	if !strings.Contains(text, "!") && !strings.HasPrefix(text, "^") {
		return nil, nil, false
	}
	history := slices.Clone(e.history)
	if strings.HasPrefix(text, "^") {
		parts := strings.SplitN(text[1:], "^", 3)
		if len(parts) < 2 || parts[0] == "" {
			return nil, nil, false
		}
		rest := ""
		if len(parts) == 3 {
			rest = parts[2]
		}
		for _, line := range e.holding(parts[0]) {
			if strings.Contains(line, parts[0]) {
				runs = append(runs, strings.Replace(line, parts[0], parts[1], 1)+rest)
			}
		}
		return runs, nil, true
	}
	results := []string{""}
	quoted, double, print := false, false, false
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\\' && !quoted && i+1 < len(text):
			results = appendAll(results, text[i:i+2])
			i += 2
			continue
		case c == '\'' && !double:
			quoted = !quoted
		case c == '"' && !quoted:
			double = !double
		}
		if c != '!' || quoted || i+1 >= len(text) || strings.IndexByte(" \t\n=(\"", text[i+1]) >= 0 {
			results = appendAll(results, text[i:i+1])
			i++
			continue
		}
		end, values, only := e.designator(text, i, history)
		if values == nil {
			results = appendAll(results, text[i:i+1])
			i++
			continue
		}
		designated = true
		print = print || only
		var next []string
		for _, result := range results {
			for _, value := range values {
				if len(next) >= maxEdits {
					e.out.lost = true
					break
				}
				next = append(next, result+value)
			}
		}
		results = next
		i = end
	}
	results = slices.DeleteFunc(results, func(result string) bool { return result == text })
	if print {
		return nil, results, designated
	}
	return results, nil, designated
}

// Each text with the suffix
func appendAll(texts []string, suffix string) []string {
	for i := range texts {
		texts[i] += suffix
	}
	return texts
}

// The end of the history expansion at i, the values it may stand for, nil when the ! starts none, and whether a :p makes the line only print
func (e *editing) designator(text string, i int, history []string) (int, []string, bool) {
	j := i + 1
	var events []string
	switch c := text[j]; {
	case c == '!':
		events, j = history, j+1
	case c == '#':
		events, j = []string{text[:i]}, j+1
	case c == '$' || c == '^' || c == '*' || c == ':':
		events = history
	case c == '-' || c >= '0' && c <= '9':
		for j++; j < len(text) && text[j] >= '0' && text[j] <= '9'; j++ {
		}
		events = history
	case c == '?':
		end := strings.IndexAny(text[j+1:], "?\n")
		needle := text[j+1:]
		if end >= 0 {
			needle = text[j+1 : j+1+end]
			j += end + 2
		} else {
			j = len(text)
		}
		for _, line := range e.holding(needle) {
			if strings.Contains(line, needle) {
				events = append(events, line)
			}
		}
	default:
		start := j
		for j < len(text) && strings.IndexByte(" \t\n:;&|<>()\"'", text[j]) < 0 {
			j++
		}
		prefix := text[start:j]
		if prefix == "" {
			return i + 1, nil, false
		}
		for _, line := range e.holding(prefix) {
			if strings.HasPrefix(line, prefix) {
				events = append(events, line)
			}
		}
	}
	if len(e.around.history) > maxRecall {
		e.out.beyond = true
	}
	// The word designator: after a colon, or $ ^ * right after the event
	selector := ""
	if j < len(text) && (text[j] == '$' || text[j] == '^' || text[j] == '*') && (j == i+1 || text[j-1] == '!') {
		selector, j = text[j:j+1], j+1
	} else if j+1 < len(text) && text[j] == ':' && strings.IndexByte("0123456789^$*-%", text[j+1]) >= 0 {
		start := j + 1
		for j = start; j < len(text) && strings.IndexByte("0123456789^$*-%", text[j]) >= 0; j++ {
		}
		selector = text[start:j]
	}
	// The modifiers
	var modifiers []string
	for j+1 < len(text) && text[j] == ':' {
		m := text[j+1]
		switch {
		case m == 's' || m == 'g' && j+2 < len(text) && text[j+2] == 's':
			start := j + 2
			if m == 'g' {
				start++
			}
			if start >= len(text) {
				return len(text), []string{}, false
			}
			delimiter := text[start]
			parts := strings.SplitN(text[start+1:], string(delimiter), 3)
			body := string(m) + "\x00" + parts[0]
			consumed := start + 1 + len(parts[0])
			if len(parts) > 1 {
				body += "\x00" + parts[1]
				consumed += 1 + len(parts[1])
				if len(parts) > 2 {
					consumed++
				}
			} else {
				body += "\x00"
			}
			modifiers = append(modifiers, body)
			j = consumed
		case m == '&' || m == 'g' && j+2 < len(text) && text[j+2] == '&':
			modifiers = append(modifiers, "&")
			j += 2
			if m == 'g' {
				j++
			}
		case strings.IndexByte("htrepqxaAG", m) >= 0:
			modifiers = append(modifiers, string(m))
			j += 2
		default:
			values, only := applyAll(events, selector, modifiers)
			return j, values, only
		}
	}
	values, only := applyAll(events, selector, modifiers)
	return j, values, only
}

// The values of the events with the word designator and the modifiers applied, and whether a :p among the modifiers makes them only print
func applyAll(events []string, selector string, modifiers []string) ([]string, bool) {
	out := []string{}
	for _, event := range events {
		if value, ok := applyOne(event, selector, modifiers); ok && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out, slices.Contains(modifiers, "p")
}

// One event with the word designator and the modifiers applied, false when bash would fail it
func applyOne(event, selector string, modifiers []string) (string, bool) {
	words := strings.Fields(event)
	value := event
	index := func(text string) (int, bool) {
		switch text {
		case "^":
			return 1, true
		case "$":
			return len(words) - 1, true
		case "":
			return 0, true
		}
		n, err := strconv.Atoi(text)
		return n, err == nil
	}
	switch {
	case selector == "":
	case selector == "*":
		value = strings.Join(words[min(1, len(words)):], " ")
	case strings.HasSuffix(selector, "*"):
		n, ok := index(strings.TrimSuffix(selector, "*"))
		if !ok || n > len(words) {
			return "", false
		}
		value = strings.Join(words[n:], " ")
	case strings.Contains(selector[1:], "-"):
		from, to, _ := strings.Cut(selector, "-")
		a, ok1 := index(from)
		b, ok2 := index(to)
		if to == "" {
			b, ok2 = len(words)-2, true
		}
		if !ok1 || !ok2 || a < 0 || b >= len(words) || a > b {
			return "", false
		}
		value = strings.Join(words[a:b+1], " ")
	default:
		n, ok := index(strings.TrimPrefix(selector, "-"))
		if !ok || n < 0 || n >= len(words) {
			return "", false
		}
		value = words[n]
	}
	last := [2]string{}
	for _, m := range modifiers {
		switch {
		case m == "h":
			if at := strings.LastIndexByte(value, '/'); at >= 0 {
				value = value[:at]
			}
		case m == "t":
			value = value[strings.LastIndexByte(value, '/')+1:]
		case m == "r":
			if at := strings.LastIndexByte(value, '.'); at > strings.LastIndexByte(value, '/') {
				value = value[:at]
			}
		case m == "e":
			if at := strings.LastIndexByte(value, '.'); at > strings.LastIndexByte(value, '/') {
				value = value[at:]
			}
		case m == "q", m == "x":
			value = "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
		case m == "&":
			if last[0] != "" {
				value = strings.Replace(value, last[0], last[1], 1)
			}
		case strings.HasPrefix(m, "s\x00") || strings.HasPrefix(m, "g\x00"):
			parts := strings.SplitN(m, "\x00", 3)
			old, replacement := parts[1], parts[2]
			if old == "" {
				old = last[0]
			}
			replacement = strings.ReplaceAll(replacement, "&", old)
			if parts[0] == "g" {
				value = strings.ReplaceAll(value, old, replacement)
			} else {
				value = strings.Replace(value, old, replacement, 1)
			}
			last = [2]string{old, replacement}
		}
	}
	return value, true
}

// The lines a terminal's own line discipline makes of the text, for a program that reads its input with no line editor: Enter or an end of
// line character ends a line, erase, and ^H, takes back a character, kill and an interrupt, quit or suspend the line so far, word erase the
// word before, the next character after lnext goes in as it is, and every other key, an escape sequence too, goes into the line, past the
// terminal's line limit not at all. And the first line the new text reaches
func plainLines(runes []rune, start int, tty discipline) ([]string, int) {
	var lines []string
	var line []rune
	size := 0
	from, quoted := -1, false
	put := func(c rune) {
		if n := utf8.RuneLen(c); tty.limit == 0 || size+n <= tty.limit {
			line, size = append(line, c), size+n
		}
	}
	for i, c := range runes {
		if from < 0 && i >= start {
			from = len(lines)
		}
		if quoted {
			put(c)
			quoted = false
			continue
		}
		switch {
		case c == '\r' || c == '\n' || c == tty.eol || c == tty.eol2:
			if c == tty.eol || c == tty.eol2 {
				put(c)
			}
			lines, line, size = append(lines, string(line)), nil, 0
		case c == tty.erase || c == 0x08 && tty.erase == 0x7f:
			if len(line) > 0 {
				size -= utf8.RuneLen(line[len(line)-1])
				line = line[:len(line)-1]
			}
		case c == tty.kill || c == tty.intr || c == tty.quit || c == tty.susp:
			line, size = nil, 0
		case c == tty.werase:
			n := len(line)
			for n > 0 && unicode.IsSpace(line[n-1]) {
				n--
			}
			for n > 0 && !unicode.IsSpace(line[n-1]) {
				n--
			}
			line = line[:n]
			size = len(string(line))
		case c == tty.lnext:
			quoted = true
		case c == tty.eof:
		default:
			put(c)
		}
	}
	if from < 0 {
		from = len(lines)
	}
	return append(lines, string(line)), from
}
