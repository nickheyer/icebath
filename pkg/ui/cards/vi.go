package cards

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// viMode represents the editing mode of a text input when vi bindings are enabled.
type viMode int

const (
	// Insert mode behaves like standard text input.
	viInsert viMode = iota
	// Normal mode interprets keys as vi commands.
	viNormal
	// Replace mode overwrites characters under the cursor.
	viReplace
	// Visual mode selects character ranges from anchor to cursor; viVisualLine selects full lines.
	viVisual
	viVisualLine
)

// viKey represents a vi keystroke: either a literal rune or a named control/special key
// encoded using control characters or private-use runes so macros round-trip cleanly through registers.
type viKey rune

const (
	viNewline viKey = '\n'
	viEnter   viKey = '\r'
	// viRedo is Ctrl+R.
	viRedo viKey = 0x12
	viEsc  viKey = 0x1b
	// viBack is Backspace.
	viBack   viKey = 0x7f
	viUp     viKey = 0xf700
	viDown   viKey = 0xf701
	viLeft   viKey = 0xf702
	viRight  viKey = 0xf703
	viDelete viKey = 0xf728
	viHome   viKey = 0xf729
	viEnd    viKey = 0xf72b
)

// named reports whether the key is a named special key rather than a typed character.
func (k viKey) named() bool {
	switch k {
	case viNewline, viEnter, viRedo, viEsc, viBack:
		return true
	}
	return k >= viUp && k <= viEnd
}

// viKeys converts a string into typed viKey values.
func viKeys(text string) []viKey {
	out := make([]viKey, 0, len(text))
	for _, r := range text {
		if r != '\r' {
			out = append(out, viKey(r))
		}
	}
	return out
}

const (
	// viToEnd is the sentinel column sticky across j/k after '$'.
	viToEnd = 1 << 30
	// viMost caps numeric command counts.
	viMost = 1 << 16
	// viBudget bounds total keys executed per press to prevent infinite recursive macros.
	viBudget = 1 << 16
)

// viDo specifies the side effect a vi command requests beyond updating text and cursor.
type viDo int

const (
	viDoNothing viDo = iota
	viDoSend
	viDoUndo
	viDoRedo
	viDoPaste
)

// viDid describes post-key side effects requested by vi execution alongside updated text and cursor.
type viDid struct {
	do viDo
	// n is the undo, redo, or paste repeat count.
	n int
	// copy stores clipboard text when copied is true.
	copy   string
	copied bool
	// near and far define the visual selection endpoints (start at near, caret at far) as rune offsets.
	near, far int
	// missed stores the failed search pattern for display.
	missed string
}

// viReg stores register text and whether it is linewise (trailing newline per line).
type viReg struct {
	text  string
	lines bool
}

// viQueued represents a pending execution step (key or literal text for insert mode).
// auto distinguishes macro/repeat-queued steps from direct user input.
type viQueued struct {
	k    viKey
	text []rune
	auto bool
}

// viChange records the last repeatable edit, its repeat count (0 if unset), and whether it came from visual mode.
type viChange struct {
	steps  []viQueued
	n      int
	visual bool
}

// viTyping tracks an active insert or replace session for repeat ('.') and undo grouping,
// recording initial state, repeat count, opened line ('o'/'O'), or overwritten characters for replace.
type viTyping struct {
	ok      bool
	text    []rune
	at      int
	n       int
	times   int
	open    rune
	keys    []viQueued
	visual  bool
	covered []rune
	typed   []viKey
}

// viCmd tracks a partially entered command in normal or visual mode.
type viCmd struct {
	// n1 and n2 store pre-operator and post-operator numeric counts (0 if unset).
	n1, n2 int
	reg    rune
	op     string
	// wait stores the pending key waiting for a character argument (register, motion, replace, macro, or text object).
	wait rune
	// asking is '/' or '?' during inline search input, with query storing the entered text.
	asking rune
	query  []rune
	// shown formats the pending command for the status line; keys records command keystrokes without counts.
	shown []rune
	keys  []viQueued
}

// count returns the effective repeat count (n1*n2, or 1 when neither was entered) and whether any count was supplied.
func (c *viCmd) count() (int, bool) {
	return min(max(c.n1, 1)*max(c.n2, 1), viMost), c.n1 > 0 || c.n2 > 0
}

// digit consumes a count digit and returns false when key is not part of a count (leading '0' means line start).
func (c *viCmd) digit(k viKey) bool {
	if k < '0' || k > '9' || c.wait != 0 {
		return false
	}
	n := &c.n1
	if c.op != "" {
		n = &c.n2
	}
	if k == '0' && *n == 0 {
		return false
	}
	*n = min(*n*10+int(k-'0'), viMost)
	c.shown = append(c.shown, rune(k))
	return true
}

// viKind specifies how an operator applies a motion range (characterwise exclusive/inclusive, or linewise).
type viKind int

const (
	viExclusive viKind = iota
	viInclusive
	viLinewise
)

// viRange identifies an operator target range from first to last rune offset along with its inclusion kind.
type viRange struct {
	from, to int
	kind     viKind
}

// span resolves the range into [a, b) rune offsets; linewise spans run from line start to line end without trailing newline.
func (r viRange) span(t []rune, visual bool) (int, int) {
	if r.kind == viLinewise {
		return viLineStart(t, r.from), viLineEnd(t, r.to)
	}
	if r.kind == viInclusive && r.to < len(t) && (t[r.to] != '\n' || visual) {
		return r.from, r.to + 1
	}
	return r.from, r.to
}

// viDrawn caches the active visual selection text and endpoints rendered on the textarea.
type viDrawn struct {
	ok        bool
	value     string
	near, far int
}

// viSought records a search pattern, direction, and whole-word matching mode.
type viSought struct {
	text  []rune
	back  bool
	whole bool
}

// viChosen saves the previous visual selection for reselection via gv.
type viChosen struct {
	ok         bool
	mode       viMode
	anchor, at int
}

// vi stores vim modal state for a composer input; commands return updated text and cursor snapshots applied via composer.restore.
type vi struct {
	on   bool
	mode viMode
	cmd  viCmd
	// anchor is the fixed start of a visual selection; at is the active cursor while the textarea caret shows the far end.
	anchor, at int
	drawn      viDrawn
	// want stores the target column for vertical motions when wants is true; vertical preserves want across consecutive up/down steps.
	want     int
	wants    bool
	vertical bool
	// find records the last f/F/t/T target character for ';' and ',' repeat motions.
	find, found rune
	search      viSought
	// missed records a failed search pattern during the active key press.
	missed string
	regs   map[rune]viReg
	typing viTyping
	last   viChange
	// stopped records the last insert exit offset (for gi) and inserted text (for the '.' register).
	stopped  int
	inserted string
	// rec is the active macro recording register (0 if inactive); recorded accumulates recorded keys.
	rec      rune
	recorded []viKey
	// played records the last executed macro register for '@@'.
	played rune
	// queue stores pending queued steps; waiting pauses execution while async clipboard paste resolves.
	queue   []viQueued
	waiting bool
	chosen  viChosen
	// mark tracks the pre-insert/replace undo snapshot index when marked is true so exiting groups all edits into one undo step.
	mark   int
	marked bool
}

// visual reports whether visual or visual-line mode is active.
func (v *vi) visual() bool { return v.mode == viVisual || v.mode == viVisualLine }

// pending reports whether a partial command is in progress.
func (v *vi) pending() bool { return len(v.cmd.shown) > 0 || v.cmd.asking != 0 }

// pend returns the pending command display string for normal or visual mode.
func (v *vi) pend() string { return string(v.cmd.shown) + string(v.cmd.query) }

// word returns the current mode label for display above the input.
func (v *vi) word() string {
	switch v.mode {
	case viNormal:
		return lang.T("NORMAL")
	case viReplace:
		return lang.T("REPLACE")
	case viVisual:
		return lang.T("VISUAL")
	case viVisualLine:
		return lang.T("VISUAL LINE")
	}
	return lang.T("INSERT")
}

// note appends keys handled directly by the textarea into an active macro recording.
func (v *vi) note(ks ...viKey) {
	if v.rec != 0 {
		v.recorded = append(v.recorded, ks...)
	}
}

// press executes a keystroke and drains queued macro/repeat steps until completion or an async undo/redo/paste pause;
// direct user input clears any steps waiting on an async clipboard read.
func (v *vi) press(t []rune, at int, k viKey) ([]rune, int, viDid) {
	if v.rec != 0 {
		v.recorded = append(v.recorded, k)
	}
	if v.waiting {
		v.waiting = false
		v.queue = slices.DeleteFunc(v.queue, func(q viQueued) bool { return q.auto })
	}
	v.queue = append(v.queue, viQueued{k: k})
	return v.run(t, at)
}

// run executes queued macro or repeat steps, aborting remaining automated steps if one fails.
func (v *vi) run(t []rune, at int) ([]rune, int, viDid) {
	var did viDid
	for budget := viBudget; len(v.queue) > 0 && !v.waiting; budget-- {
		if budget == 0 {
			v.queue, v.cmd = nil, viCmd{}
			break
		}
		q := v.queue[0]
		v.queue = v.queue[1:]
		var step viDid
		var ok bool
		t, at, step, ok = v.step(t, at, q)
		if step.copied {
			did.copy, did.copied = step.copy, true
		}
		if v.missed != "" {
			did.missed, v.missed = v.missed, ""
		}
		if !ok {
			v.cmd = viCmd{}
			if q.auto {
				v.queue = slices.DeleteFunc(v.queue, func(q viQueued) bool { return q.auto })
			}
		}
		if step.do != viDoNothing {
			did.do, did.n = step.do, step.n
			switch step.do {
			case viDoSend:
				v.queue = nil
			case viDoPaste:
				v.waiting = true
			}
			break
		}
	}
	if v.visual() {
		did.near, did.far = v.ends(t, at)
	}
	return t, at, did
}

// step dispatches a single queued step in the current mode.
func (v *vi) step(t []rune, at int, q viQueued) ([]rune, int, viDid, bool) {
	if q.text != nil {
		if v.mode != viInsert {
			return t, at, viDid{}, false
		}
		return viSplice(t, at, at, q.text), at + len(q.text), viDid{}, true
	}
	switch v.mode {
	case viInsert:
		return v.insertKey(t, at, q.k)
	case viReplace:
		return v.replaceKey(t, at, q.k)
	}
	v.vertical = false
	t, at, did, ok := v.command(t, at, q.k)
	if !v.pending() && !v.vertical {
		v.wants = false
	}
	return t, at, did, ok
}

// done clears partial command state and returns the updated text and cursor.
func (v *vi) done(t []rune, at int) ([]rune, int, viDid, bool) {
	v.cmd = viCmd{}
	return t, at, viDid{}, true
}

// fail cancels partial command state without modifying text.
func (v *vi) fail(t []rune, at int) ([]rune, int, viDid, bool) {
	v.cmd = viCmd{}
	return t, at, viDid{}, false
}

// more keeps partial command state open for the next keystroke.
func (v *vi) more(t []rune, at int) ([]rune, int, viDid, bool) { return t, at, viDid{}, true }

// changed records the executed command as the last repeatable change and finishes it.
func (v *vi) changed() {
	n, counted := v.cmd.count()
	if !counted {
		n = 0
	}
	v.last = viChange{steps: slices.Clone(v.cmd.keys), n: n}
	v.cmd = viCmd{}
}

// command handles a key in normal or visual mode.
func (v *vi) command(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	if c.asking != 0 {
		return v.asked(t, at, k)
	}
	if c.digit(k) {
		return v.more(t, at)
	}
	if k == viEsc {
		pending := v.pending()
		v.cmd = viCmd{}
		if !pending && v.visual() {
			return v.unselect(t, at)
		}
		return t, at, viDid{}, true
	}
	if !k.named() {
		c.shown = append(c.shown, rune(k))
	}
	c.keys = append(c.keys, viQueued{k: k})
	if w := c.wait; w != 0 {
		c.wait = 0
		return v.waited(t, at, w, k)
	}
	if c.op != "" {
		return v.operand(t, at, k)
	}
	if v.visual() {
		return v.visualKey(t, at, k)
	}
	return v.normalKey(t, at, k)
}

// normalKey executes a normal-mode command key.
func (v *vi) normalKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	n, counted := c.count()
	switch k {
	case '"', 'g', 'f', 'F', 't', 'T', 'r', '@':
		c.wait = rune(k)
		return v.more(t, at)
	case 'q':
		if v.rec != 0 {
			v.stopRecording()
			return v.done(t, at)
		}
		c.wait = 'q'
		return v.more(t, at)
	case 'd', 'c', 'y', '>', '<':
		c.op = string(rune(k))
		return v.more(t, at)
	case '/', '?':
		c.asking = rune(k)
		return v.more(t, at)
	case 'i', 'a', 'I', 'A', 'o', 'O':
		return v.insert(t, at, string(rune(k)))
	case 'R':
		return v.replace(t, at)
	case 'x', viDelete, 's':
		c.op = "d"
		if k == 's' {
			c.op = "c"
		}
		return v.motion(t, at, "l", 0)
	case 'X':
		c.op = "d"
		return v.motion(t, at, "h", 0)
	case 'D', 'C':
		c.op = "d"
		if k == 'C' {
			c.op = "c"
		}
		return v.motion(t, at, "$", 0)
	case 'S', 'Y':
		c.op = "c"
		if k == 'Y' {
			c.op = "y"
		}
		return v.whole(t, at, n)
	case '~':
		return v.tilde(t, at, n)
	case 'J':
		return v.joinLines(t, at, n, true)
	case 'p', 'P':
		return v.put(t, at, k == 'P', false)
	case 'u':
		v.cmd = viCmd{}
		return t, at, viDid{do: viDoUndo, n: n}, true
	case viRedo:
		v.cmd = viCmd{}
		return t, at, viDid{do: viDoRedo, n: n}, true
	case '.':
		return v.repeat(t, at, n, counted)
	case 'v', 'V':
		return v.choose(t, at, k)
	case viEnter:
		v.cmd = viCmd{}
		return t, at, viDid{do: viDoSend}, true
	case viNewline:
		return v.done(t, at)
	}
	return v.motion(t, at, viMotions()[k], 0)
}

// visualKey executes a visual-mode key (extending selection on motions, running operators, and returning to normal mode).
func (v *vi) visualKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	sel := v.selection(t, at)
	switch k {
	case '"', 'g', 'f', 'F', 't', 'T', 'r', 'i', 'a':
		c.wait = rune(k)
		return v.more(t, at)
	case '/', '?':
		c.asking = rune(k)
		return v.more(t, at)
	case 'v', 'V':
		mode := viVisual
		if k == 'V' {
			mode = viVisualLine
		}
		if v.mode == mode {
			return v.unselect(t, at)
		}
		v.mode = mode
		return v.done(t, at)
	case 'o', 'O':
		v.anchor, at = at, v.anchor
		return v.done(t, at)
	case 'd', 'x', viDelete:
		c.op = "d"
	case 'X', 'D':
		c.op, sel.kind = "d", viLinewise
	case 'c', 's':
		c.op = "c"
	case 'C', 'S', 'R':
		c.op, sel.kind = "c", viLinewise
	case 'y':
		c.op = "y"
	case 'Y':
		c.op, sel.kind = "y", viLinewise
	case '>', '<':
		c.op = string(rune(k))
	case '~':
		c.op = "g~"
	case 'u':
		c.op = "gu"
	case 'U':
		c.op = "gU"
	case 'J':
		return v.joinSelection(t, at, true)
	case 'p', 'P':
		return v.putOver(t, at, k == 'P')
	case viEnter:
		v.cmd = viCmd{}
		return t, at, viDid{do: viDoSend}, true
	case viNewline, viRedo:
		return v.done(t, at)
	default:
		return v.motion(t, at, viMotions()[k], 0)
	}
	return v.operate(t, at, sel, false)
}

// operand consumes the target after an operator (doubled operator for linewise, text object, or motion).
func (v *vi) operand(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	n, _ := c.count()
	switch {
	case c.op == string(rune(k)) || c.op == "g"+string(rune(k)) && (k == '~' || k == 'u' || k == 'U'):
		return v.whole(t, at, n)
	case k == 'i' || k == 'a' || k == 'g' || k == 'f' || k == 'F' || k == 't' || k == 'T':
		c.wait = rune(k)
		return v.more(t, at)
	case k == '/' || k == '?':
		c.asking = rune(k)
		return v.more(t, at)
	case c.op == "c" && (k == 'w' || k == 'W'):
		return v.changeWord(t, at, k == 'W', n)
	}
	return v.motion(t, at, viMotions()[k], 0)
}

// waited consumes the argument key for a multi-key command.
func (v *vi) waited(t []rune, at int, w rune, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	n, _ := c.count()
	switch w {
	case '"':
		if k.named() || !viRegister(rune(k)) {
			return v.fail(t, at)
		}
		c.reg = rune(k)
		return v.more(t, at)
	case 'q':
		if k.named() || !viRecordable(rune(k)) {
			return v.fail(t, at)
		}
		v.rec, v.recorded = rune(k), nil
		return v.done(t, at)
	case '@':
		return v.play(t, at, k, n)
	case 'r':
		if v.visual() {
			return v.replaceSelection(t, at, k)
		}
		return v.replaceChars(t, at, k, n)
	case 'f', 'F', 't', 'T':
		if k.named() {
			return v.fail(t, at)
		}
		v.find, v.found = w, rune(k)
		return v.motion(t, at, string(w), rune(k))
	case 'g':
		return v.gKey(t, at, k)
	case 'i', 'a':
		return v.object(t, at, w == 'a', k)
	}
	return v.fail(t, at)
}

// gKey executes a 'g'-prefixed command key.
func (v *vi) gKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	n, _ := c.count()
	name := "g" + string(rune(k))
	switch {
	case c.op != "" && (k == '~' || k == 'u' || k == 'U'):
		if c.op != name {
			return v.fail(t, at)
		}
		return v.whole(t, at, n)
	case c.op != "":
	case k == '~' || k == 'u' || k == 'U':
		c.op = name
		if v.visual() {
			return v.operate(t, at, v.selection(t, at), false)
		}
		return v.more(t, at)
	case k == 'J' && v.visual():
		return v.joinSelection(t, at, false)
	case k == 'J':
		return v.joinLines(t, at, n, false)
	case v.visual():
	case k == 'v':
		return v.reselect(t, at)
	case k == 'p' || k == 'P':
		return v.put(t, at, k == 'P', true)
	case k == 'I' || k == 'i':
		return v.insert(t, at, name)
	}
	return v.motion(t, at, name, 0)
}

// asked handles a key during '/' or '?' search entry (Enter executes, Esc cancels, Backspace edits or cancels when empty).
func (v *vi) asked(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	c := &v.cmd
	c.keys = append(c.keys, viQueued{k: k})
	switch k {
	case viEsc:
		return v.done(t, at)
	case viBack:
		if len(c.query) == 0 {
			return v.done(t, at)
		}
		c.query = c.query[:len(c.query)-1]
		return v.more(t, at)
	case viEnter:
		q := slices.Clone(c.query)
		if len(q) == 0 {
			q = v.search.text
		}
		if len(q) == 0 {
			return v.fail(t, at)
		}
		v.search = viSought{text: q, back: c.asking == '?'}
		c.asking, c.query = 0, nil
		return v.motion(t, at, "n", 0)
	}
	if !k.named() {
		c.query = append(c.query, rune(k))
	}
	return v.more(t, at)
}

// viMotions maps motion keys to motion identifiers, built on first use.
var viMotions = sync.OnceValue(func() map[viKey]string {
	return map[viKey]string{
		'h': "h", 'l': "l", 'j': "j", 'k': "k", 'w': "w", 'W': "W", 'b': "b", 'B': "B", 'e': "e", 'E': "E", '0': "0", '^': "^", '$': "$",
		'|': "|", 'G': "G", '%': "%", '{': "{", '}': "}", 'n': "n", 'N': "N", '*': "*", '#': "#", ';': ";", ',': ",", ' ': " ", '+': "+",
		'-': "-", '_': "_", viBack: "bs", viLeft: "h", viRight: "l", viUp: "k", viDown: "j", viHome: "0", viEnd: "$",
	}
})

// viOne reports whether deletions by the motion always go to numbered register '1', matching vim.
func viOne(name string) bool {
	switch name {
	case "%", "{", "}", "n", "N", "*", "#", "g*", "g#":
		return true
	}
	return false
}

// motion applies a motion for an active operator, visual selection update, or normal-mode cursor move.
func (v *vi) motion(t []rune, at int, name string, arg rune) ([]rune, int, viDid, bool) {
	c := &v.cmd
	n, counted := c.count()
	to, kind, ok := v.move(t, at, name, arg, n, counted)
	if !ok {
		return v.fail(t, at)
	}
	if c.op != "" {
		r := viRange{from: min(at, to), to: max(at, to), kind: kind}
		if kind == viExclusive {
			r = viAdjust(t, r)
		}
		return v.operate(t, at, r, viOne(name))
	}
	v.cmd = viCmd{}
	if v.visual() {
		return t, min(to, len(t)), viDid{}, true
	}
	return t, viHeld(t, to), viDid{}, true
}

// move computes the destination offset and operator range kind for motion name from at with count n.
func (v *vi) move(t []rune, at int, name string, arg rune, n int, counted bool) (int, viKind, bool) {
	op, visual := v.cmd.op != "", v.visual()
	ls, le := viLineStart(t, at), viLineEnd(t, at)
	switch name {
	case "h":
		if at == ls {
			return at, viExclusive, op
		}
		return max(at-n, ls), viExclusive, true
	case "l":
		limit := viLineLast(t, at)
		if op {
			limit = le
		}
		if at >= limit {
			return at, viExclusive, op
		}
		return min(at+n, limit), viExclusive, true
	case " ", "bs":
		if op {
			if name == " " {
				return v.move(t, at, "l", 0, n, counted)
			}
			return v.move(t, at, "h", 0, n, counted)
		}
		to := at
		for range n {
			switch {
			case name == " " && to < viLineLast(t, to):
				to++
			case name == " " && viLineEnd(t, to) < len(t):
				to = viLineEnd(t, to) + 1
			case name == "bs" && to > viLineStart(t, to):
				to--
			case name == "bs" && to > 0:
				to = viLineLast(t, to-1)
			}
		}
		return to, viExclusive, to != at
	case "j", "k":
		line, lines := viLine(t, at), viLines(t)
		if name == "j" && line == lines-1 || name == "k" && line == 0 {
			return at, viLinewise, false
		}
		target := line + n
		if name == "k" {
			target = line - n
		}
		start := viLineAt(t, min(max(target, 0), lines-1))
		col := at - ls
		if v.wants {
			col = v.want
		}
		v.want, v.wants, v.vertical = col, true, true
		if visual && col == viToEnd {
			return viLineEnd(t, start), viLinewise, true
		}
		return start + min(col, viLineLast(t, start)-start), viLinewise, true
	case "+", "-", "_":
		line, lines := viLine(t, at), viLines(t)
		target := line + n
		switch {
		case name == "-" && line == 0, name == "+" && line == lines-1, name == "_" && n > 1 && line == lines-1:
			return at, viLinewise, false
		case name == "-":
			target = line - n
		case name == "_":
			target = line + n - 1
		}
		return viFirst(t, viLineAt(t, min(max(target, 0), lines-1))), viLinewise, true
	case "w", "W":
		to, ok := viWordForward(t, at, n, name == "W", op)
		if !ok && !op {
			return at, viExclusive, false
		}
		kind := viExclusive
		if to > at && to == viLineEnd(t, to) && to > viLineStart(t, to) {
			to--
			if op {
				kind = viInclusive
			}
		}
		return to, kind, true
	case "b", "B":
		to, ok := viWordBack(t, at, n, name == "B")
		return to, viExclusive, ok
	case "e", "E":
		to, ok := viWordEnd(t, at, n, name == "E", false, false)
		if !ok && !op {
			return at, viInclusive, false
		}
		if to > at && to == viLineEnd(t, to) && to > viLineStart(t, to) {
			to--
		}
		return to, viInclusive, true
	case "ge", "gE":
		to, ok := viWordEndBack(t, at, n, name == "gE")
		return to, viInclusive, ok
	case "0":
		return ls, viExclusive, true
	case "^":
		return viFirst(t, at), viExclusive, true
	case "$", "g_":
		line, lines := viLine(t, at), viLines(t)
		if n > 1 && line == lines-1 {
			return at, viInclusive, false
		}
		start := viLineAt(t, min(line+n-1, lines-1))
		end := viLineEnd(t, start)
		if name == "g_" {
			for end > start && viBlank(t[end-1]) {
				end--
			}
			return max(end-1, start), viInclusive, true
		}
		v.want, v.wants, v.vertical = viToEnd, true, true
		if visual {
			return end, viInclusive, true
		}
		return max(end-1, start), viInclusive, true
	case "|":
		return ls + min(n-1, viLineLast(t, at)-ls), viExclusive, true
	case "gg", "G":
		line := 0
		if name == "G" {
			line = viLines(t) - 1
		}
		if counted {
			line = min(n-1, viLines(t)-1)
		}
		return viFirst(t, viLineAt(t, line)), viLinewise, true
	case "f", "F", "t", "T":
		return viFindChar(t, at, rune(name[0]), arg, n, false)
	case ";", ",":
		if v.find == 0 {
			return at, viExclusive, false
		}
		kind := v.find
		if name == "," {
			kind = map[rune]rune{'f': 'F', 'F': 'f', 't': 'T', 'T': 't'}[kind]
		}
		return viFindChar(t, at, kind, v.found, n, true)
	case "%":
		if counted {
			if n > 100 {
				return at, viLinewise, false
			}
			line := max((n*viLines(t)+99)/100-1, 0)
			return viFirst(t, viLineAt(t, line)), viLinewise, true
		}
		for i := at; i < le; i++ {
			if strings.ContainsRune("()[]{}", t[i]) {
				to, ok := viPartner(t, i)
				return to, viInclusive, ok
			}
		}
		return at, viInclusive, false
	case "{", "}":
		return viParagraph(t, at, n, name == "}")
	case "n", "N":
		if len(v.search.text) == 0 {
			return at, viExclusive, false
		}
		return v.seek(t, at, v.search.text, v.search.back != (name == "N"), v.search.whole, n)
	case "*", "#", "g*", "g#":
		word, start, whole, ok := viWordAt(t, at)
		if !ok {
			return at, viExclusive, false
		}
		back := strings.HasSuffix(name, "#")
		whole = whole && !strings.HasPrefix(name, "g")
		v.search = viSought{text: word, back: back, whole: whole}
		return v.seek(t, start, word, back, whole, n)
	}
	return at, viExclusive, false
}

// seek jumps to the nth match of query, recording missed text if no match is found.
func (v *vi) seek(t []rune, at int, q []rune, back, whole bool, n int) (int, viKind, bool) {
	to, ok := viSeek(t, at, q, back, whole, n)
	if !ok {
		v.missed = string(q)
	}
	return to, viExclusive, ok
}

// operate applies the pending operator to range, putting special motions into register '1' on delete.
func (v *vi) operate(t []rune, at int, r viRange, special bool) ([]rune, int, viDid, bool) {
	c := v.cmd
	n, counted := c.count()
	visual := v.visual()
	steps, nn := slices.Clone(c.keys), 0
	if counted {
		nn = n
	}
	if visual {
		steps, nn = v.visualSteps(t, at), 0
		v.chosen = viChosen{ok: true, mode: v.mode, anchor: v.anchor, at: at}
		v.mode = viNormal
	}
	v.cmd = viCmd{}
	if c.op == "d" && r.kind != viLinewise && !visual && viLine(t, r.from) < viLine(t, r.to) {
		// Deleting across lines that leaves only whitespace before/after promotes the range to linewise.
		end := r.to
		if r.kind == viInclusive && end < len(t) && t[end] != '\n' {
			end++
		}
		for end < len(t) && viBlank(t[end]) {
			end++
		}
		if (end == len(t) || t[end] == '\n') && viInIndent(t, r.from, 0) {
			r.kind = viLinewise
		}
	}
	lines := r.kind == viLinewise
	a, b := r.span(t, visual)
	taken := viReg{text: string(t[a:b]), lines: lines}
	if lines {
		taken.text += "\n"
	}
	switch c.op {
	case "y":
		did, ok := v.store(c.reg, taken, true, false)
		if !ok {
			return t, at, viDid{}, false
		}
		to := a
		if lines {
			to = r.from
		}
		return t, viHeld(t, to), did, true
	case "d", "c":
		did, ok := v.store(c.reg, taken, false, special)
		if !ok {
			return t, at, viDid{}, false
		}
		if c.op == "c" {
			out := viSplice(t, a, b, nil)
			v.begin(out, a, steps, nn, 1, 0, visual)
			return out, a, did, true
		}
		v.last = viChange{steps: steps, n: nn, visual: visual}
		if lines {
			da, db := viCut(t, a, b)
			out := viSplice(t, da, db, nil)
			return out, viFirst(out, min(da, len(out))), did, true
		}
		out := viSplice(t, a, b, nil)
		return out, viHeld(out, a), did, true
	case ">", "<":
		by := 1
		if visual {
			by = n
		}
		out := slices.Clone(t)
		first, last := viLine(t, a), viLine(t, b)
		for line := first; line <= last; line++ {
			s := viLineAt(out, line)
			e := viLineEnd(out, s)
			if s == e {
				continue
			}
			i, width := s, 0
			for ; i < e && viBlank(out[i]); i++ {
				if out[i] == '\t' {
					width += 4 - width%4
				} else {
					width++
				}
			}
			if c.op == ">" {
				width += 4 * by
			} else {
				width = max(width-4*by, 0)
			}
			out = viSplice(out, s, i, []rune(strings.Repeat(" ", width)))
		}
		v.last = viChange{steps: steps, n: nn, visual: visual}
		return out, viFirst(out, viLineAt(out, first)), viDid{}, true
	}
	out := slices.Clone(t)
	for i := a; i < b; i++ {
		out[i] = viCase(c.op, out[i])
	}
	v.last = viChange{steps: steps, n: nn, visual: visual}
	to := a
	if lines {
		to = r.from
	}
	return out, viHeld(out, to), viDid{}, true
}

// whole applies the active operator to n full lines starting from the cursor line (doubled operator).
func (v *vi) whole(t []rune, at, n int) ([]rune, int, viDid, bool) {
	line, lines := viLine(t, at), viLines(t)
	if n > 1 && line == lines-1 {
		return v.fail(t, at)
	}
	return v.operate(t, at, viRange{from: at, to: viLineAt(t, min(line+n-1, lines-1)), kind: viLinewise}, false)
}

// changeWord implements cw and cW (moving to word end on words, or to the next word across whitespace).
func (v *vi) changeWord(t []rune, at int, big bool, n int) ([]rune, int, viDid, bool) {
	if at < len(t) && t[at] != '\n' && !viBlank(t[at]) {
		to, _ := viWordEnd(t, at, n, big, true, false)
		if to > at && to == viLineEnd(t, to) && to > viLineStart(t, to) {
			to--
		}
		return v.operate(t, at, viRange{from: at, to: to, kind: viInclusive}, false)
	}
	if big {
		return v.motion(t, at, "W", 0)
	}
	return v.motion(t, at, "w", 0)
}

// insert enters insert mode at the target position (i, a, I, gI, A, o, O, or gi), repeating typed text count times.
func (v *vi) insert(t []rune, at int, name string) ([]rune, int, viDid, bool) {
	n, counted := v.cmd.count()
	ls, le := viLineStart(t, at), viLineEnd(t, at)
	var open rune
	switch name {
	case "a":
		at = min(at+1, le)
	case "I":
		for at = ls; at < le && viBlank(t[at]); at++ {
		}
	case "gI":
		at = ls
	case "A":
		at = le
	case "gi":
		at = min(v.stopped, len(t))
	case "o":
		t, at, open = viSplice(t, le, le, []rune{'\n'}), le+1, 'o'
	case "O":
		t, at, open = viSplice(t, ls, ls, []rune{'\n'}), ls, 'O'
	}
	nn := 0
	if counted {
		nn = n
	}
	v.begin(t, at, v.cmd.keys, nn, n, open, false)
	return t, at, viDid{}, true
}

// begin starts tracking an active insert session from initial text and cursor.
func (v *vi) begin(t []rune, at int, steps []viQueued, n, times int, open rune, visual bool) {
	v.typing = viTyping{ok: true, text: slices.Clone(t), at: at, n: n, times: max(times, 1), open: open, keys: slices.Clone(steps),
		visual: visual}
	v.cmd = viCmd{}
	v.mode = viInsert
}

// typed initializes repeat state for an unprefixed insert from pre-edit snapshot text and cursor.
func (v *vi) typed(t []rune, at int) {
	if v.mode == viInsert && !v.typing.ok {
		v.typing = viTyping{ok: true, text: slices.Clone(t), at: at, times: 1, keys: []viQueued{{k: 'i'}}}
	}
}

// insertKey handles queued automated keys in insert mode (macro, repeat, or tests; direct user input goes straight to textarea).
func (v *vi) insertKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	switch k {
	case viEsc:
		return v.stop(t, at)
	case viEnter:
		return t, at, viDid{do: viDoSend}, true
	case viRedo:
		return t, at, viDid{do: viDoRedo, n: 1}, true
	case viUp, viDown, viLeft, viRight, viHome, viEnd:
		// Any cursor motion splits the active insert undo group and starts a new repeatable insert.
		v.typing.ok = false
		return t, viStep(t, at, k), viDid{}, true
	}
	v.typed(t, at)
	switch k {
	case viBack:
		if at == 0 {
			return t, at, viDid{}, true
		}
		return viSplice(t, at-1, at, nil), at - 1, viDid{}, true
	case viDelete:
		if at == len(t) {
			return t, at, viDid{}, true
		}
		return viSplice(t, at, at+1, nil), at, viDid{}, true
	}
	return viSplice(t, at, at, []rune{rune(k)}), at + 1, viDid{}, true
}

// stop exits insert mode to normal mode, repeating inserted text count times, updating '.' and the '.' register,
// and stepping back onto the last typed character unless at line start.
func (v *vi) stop(t []rune, at int) ([]rune, int, viDid, bool) {
	if s := v.typing; s.ok {
		back, fwd, put := viInserted(s.text, s.at, t)
		if back == 0 && fwd == 0 && len(put) > 0 && s.times > 1 {
			again := put
			if s.open != 0 {
				again = append([]rune{'\n'}, put...)
			}
			add := make([]rune, 0, len(again)*(s.times-1))
			for range s.times - 1 {
				add = append(add, again...)
			}
			t, at = viSplice(t, at, at, add), at+len(add)
		}
		steps := slices.Clone(s.keys)
		for range back {
			steps = append(steps, viQueued{k: viBack})
		}
		for range fwd {
			steps = append(steps, viQueued{k: viDelete})
		}
		if len(put) > 0 {
			steps = append(steps, viQueued{text: slices.Clone(put)})
		}
		v.last = viChange{steps: append(steps, viQueued{k: viEsc}), n: s.n, visual: s.visual}
		v.inserted = string(put)
	}
	v.typing, v.mode, v.cmd, v.stopped = viTyping{}, viNormal, viCmd{}, at
	if at > viLineStart(t, at) {
		at--
	}
	return t, at, viDid{}, true
}

// viInserted diffs the initial snapshot text against the current text to extract prefix removal count and inserted string.
func viInserted(was []rune, at int, now []rune) (int, int, []rune) {
	p := 0
	for p < at && p < len(now) && was[p] == now[p] {
		p++
	}
	s := 0
	for s < len(was)-at && s < len(now)-p && was[len(was)-1-s] == now[len(now)-1-s] {
		s++
	}
	return at - p, len(was) - s - at, now[p : len(now)-s]
}

// replace enters replace mode, repeating overwritten/inserted keystrokes count times.
func (v *vi) replace(t []rune, at int) ([]rune, int, viDid, bool) {
	n, counted := v.cmd.count()
	nn := 0
	if counted {
		nn = n
	}
	v.typing = viTyping{ok: true, n: nn, times: n, keys: slices.Clone(v.cmd.keys)}
	v.cmd = viCmd{}
	v.mode = viReplace
	return t, at, viDid{}, true
}

// replaceKey handles keys in replace mode (overwrite, restore on backspace, or exit to normal mode on Esc).
func (v *vi) replaceKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	s := &v.typing
	switch k {
	case viEsc:
		if s.ok {
			typed := slices.Clone(s.typed)
			for range s.times - 1 {
				for _, k := range typed {
					t, at = v.over(t, at, k)
				}
			}
			steps := slices.Clone(s.keys)
			for _, k := range typed {
				steps = append(steps, viQueued{k: k})
			}
			v.last = viChange{steps: append(steps, viQueued{k: viEsc}), n: s.n}
		}
		v.typing, v.mode, v.stopped = viTyping{}, viNormal, at
		if at > viLineStart(t, at) {
			at--
		}
		return t, at, viDid{}, true
	case viBack:
		if len(s.covered) == 0 {
			if at > viLineStart(t, at) {
				at--
			}
			return t, at, viDid{}, true
		}
		was := s.covered[len(s.covered)-1]
		s.covered, s.typed = s.covered[:len(s.covered)-1], s.typed[:len(s.typed)-1]
		at--
		if was < 0 {
			return viSplice(t, at, at+1, nil), at, viDid{}, true
		}
		t[at] = was
		return t, at, viDid{}, true
	case viEnter:
		return t, at, viDid{do: viDoSend}, true
	case viRedo, viDelete:
		return t, at, viDid{}, true
	case viUp, viDown, viLeft, viRight, viHome, viEnd:
		// Moving resets replace tracking to the new cursor position.
		v.typing = viTyping{ok: true, times: 1, keys: []viQueued{{k: 'R'}}}
		return t, viStep(t, at, k), viDid{}, true
	}
	t, at = v.over(t, at, k)
	return t, at, viDid{}, true
}

// over overwrites a single character in replace mode, or appends at line end before a newline.
func (v *vi) over(t []rune, at int, k viKey) ([]rune, int) {
	s := &v.typing
	s.typed = append(s.typed, k)
	if k != viNewline && at < viLineEnd(t, at) {
		s.covered = append(s.covered, t[at])
		t[at] = rune(k)
		return t, at + 1
	}
	s.covered = append(s.covered, -1)
	return viSplice(t, at, at, []rune{rune(k)}), at + 1
}

// replaceChars implements 'r', replacing n characters from the cursor with the typed character (or newline).
func (v *vi) replaceChars(t []rune, at int, k viKey, n int) ([]rune, int, viDid, bool) {
	if at+n > viLineEnd(t, at) || k.named() && k != viEnter && k != viNewline {
		return v.fail(t, at)
	}
	v.changed()
	if k == viEnter || k == viNewline {
		return viSplice(t, at, at+n, []rune{'\n'}), at + 1, viDid{}, true
	}
	for i := at; i < at+n; i++ {
		t[i] = rune(k)
	}
	return t, at + n - 1, viDid{}, true
}

// replaceSelection implements 'r' in visual mode, replacing non-newline characters in the selection.
func (v *vi) replaceSelection(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	if k.named() {
		return v.fail(t, at)
	}
	steps := v.visualSteps(t, at)
	a, b := v.selection(t, at).span(t, true)
	for i := a; i < b; i++ {
		if t[i] != '\n' {
			t[i] = rune(k)
		}
	}
	v.leaveSelection(at)
	v.last = viChange{steps: steps, visual: true}
	return t, viHeld(t, a), viDid{}, true
}

// tilde implements '~', toggling case on n characters and advancing.
func (v *vi) tilde(t []rune, at, n int) ([]rune, int, viDid, bool) {
	end := viLineEnd(t, at)
	if at >= end {
		return v.fail(t, at)
	}
	stop := min(at+n, end)
	for i := at; i < stop; i++ {
		t[i] = viCase("g~", t[i])
	}
	v.changed()
	return t, min(stop, viLineLast(t, at)), viDid{}, true
}

// joinLines implements J and gJ, joining at least two lines starting at the cursor.
func (v *vi) joinLines(t []rune, at, n int, spaces bool) ([]rune, int, viDid, bool) {
	out, to, ok := viJoin(t, at, n, spaces)
	if !ok {
		return v.fail(t, at)
	}
	v.changed()
	return out, to, viDid{}, true
}

// joinSelection implements J and gJ on visually selected lines.
func (v *vi) joinSelection(t []rune, at int, spaces bool) ([]rune, int, viDid, bool) {
	steps := v.visualSteps(t, at)
	a, b := min(v.anchor, at), max(v.anchor, at)
	out, to, ok := viJoin(t, a, max(viLine(t, b)-viLine(t, a)+1, 2), spaces)
	if !ok {
		return v.fail(t, at)
	}
	v.leaveSelection(at)
	v.last = viChange{steps: steps, visual: true}
	return out, to, viDid{}, true
}

// viJoin joins n lines from at (minimum 2), trimming leading indentation and inserting a single space unless disabled or unnecessary.
func viJoin(t []rune, at, n int, spaces bool) ([]rune, int, bool) {
	line, lines := viLine(t, at), viLines(t)
	if line == lines-1 {
		return t, at, false
	}
	start, to := viLineAt(t, line), at
	for range min(max(n-1, 1), lines-1-line) {
		end := viLineEnd(t, start)
		next := end + 1
		var put []rune
		if spaces {
			for next < len(t) && viBlank(t[next]) {
				next++
			}
			if end > start && !viBlank(t[end-1]) && next < len(t) && t[next] != '\n' && t[next] != ')' {
				put = []rune{' '}
			}
		}
		t, to = viSplice(t, end, next, put), end
	}
	return t, viHeld(t, to), true
}

// put implements p/P/gp/gP, pasting characterwise or linewise register contents and delegating clipboard registers to the input.
func (v *vi) put(t []rune, at int, before, after bool) ([]rune, int, viDid, bool) {
	reg := v.cmd.reg
	n, _ := v.cmd.count()
	if reg == '+' || reg == '*' {
		v.changed()
		if !before && at < viLineEnd(t, at) {
			at++
		}
		return t, at, viDid{do: viDoPaste, n: n}, true
	}
	r, ok := v.read(reg)
	if !ok {
		return v.fail(t, at)
	}
	v.changed()
	block := []rune(strings.Repeat(r.text, n))
	if r.lines {
		pos := viLineStart(t, at)
		if !before {
			pos = viLineEnd(t, at) + 1
		}
		var out []rune
		if pos <= len(t) {
			out = viSplice(t, pos, pos, block)
		} else {
			// Insert below the final line when it has no trailing newline.
			out = viSplice(t, len(t), len(t), append([]rune{'\n'}, block[:len(block)-1]...))
		}
		if after {
			return out, viHeld(out, pos+len(block)), viDid{}, true
		}
		return out, viFirst(out, pos), viDid{}, true
	}
	if !before && at < viLineEnd(t, at) {
		at++
	}
	out := viSplice(t, at, at, block)
	switch {
	case after:
		return out, viHeld(out, at+len(block)), viDid{}, true
	case slices.Contains(block, '\n'):
		return out, at, viDid{}, true
	}
	return out, at + len(block) - 1, viDid{}, true
}

// putOver replaces the visual selection with a register's contents, saving replaced text in the unnamed register on p.
func (v *vi) putOver(t []rune, at int, keep bool) ([]rune, int, viDid, bool) {
	reg := v.cmd.reg
	n, _ := v.cmd.count()
	steps := v.visualSteps(t, at)
	sel := v.selection(t, at)
	a, b := sel.span(t, true)
	lines := sel.kind == viLinewise
	removed := viReg{text: string(t[a:b]), lines: lines}
	if lines {
		removed.text += "\n"
	}
	clipboard := reg == '+' || reg == '*'
	r, ok := v.read(reg)
	if !ok && !clipboard {
		return v.fail(t, at)
	}
	v.leaveSelection(at)
	v.last = viChange{steps: steps, visual: true}
	if !keep {
		v.store(0, removed, false, false)
	}
	if clipboard {
		out := viSplice(t, a, b, nil)
		return out, a, viDid{do: viDoPaste, n: n}, true
	}
	block := []rune(strings.Repeat(r.text, n))
	switch {
	case lines && r.lines:
		out := viSplice(t, a, b, block[:len(block)-1])
		return out, viFirst(out, a), viDid{}, true
	case lines:
		out := viSplice(t, a, b, block)
		return out, viHeld(out, a), viDid{}, true
	case r.lines:
		out := viSplice(t, a, b, append([]rune{'\n'}, block...))
		return out, viFirst(out, a+1), viDid{}, true
	}
	out := viSplice(t, a, b, block)
	if slices.Contains(block, '\n') {
		return out, a, viDid{}, true
	}
	return out, a + len(block) - 1, viDid{}, true
}

// repeat replays the last change ('.'), optionally overriding its repeat count and advancing numbered register puts.
func (v *vi) repeat(t []rune, at, n int, counted bool) ([]rune, int, viDid, bool) {
	last := v.last
	if len(last.steps) == 0 {
		return v.fail(t, at)
	}
	v.cmd = viCmd{}
	if counted && !last.visual {
		last.n = n
	}
	steps := slices.Clone(last.steps)
	if len(steps) > 1 && steps[0].k == '"' && steps[1].k >= '1' && steps[1].k < '9' {
		steps[1].k++
	}
	var queued []viQueued
	if last.n > 0 {
		queued = viDigits(last.n)
	}
	queued = append(queued, steps...)
	for i := range queued {
		queued[i].auto = true
	}
	v.queue = append(queued, v.queue...)
	return t, at, viDid{}, true
}

// play executes macro register name (or repeats played for '@@') n times as queued keystrokes.
func (v *vi) play(t []rune, at int, k viKey, n int) ([]rune, int, viDid, bool) {
	name := rune(k)
	if k == '@' {
		name = v.played
	}
	if k.named() || name == 0 || name == '+' || name == '*' {
		return v.fail(t, at)
	}
	r, ok := v.read(name)
	if !ok {
		return v.fail(t, at)
	}
	v.played = name
	v.cmd = viCmd{}
	var queued []viQueued
	for range n {
		for _, ch := range r.text {
			if len(queued) == viBudget {
				break
			}
			queued = append(queued, viQueued{k: viKey(ch), auto: true})
		}
	}
	v.queue = append(queued, v.queue...)
	return t, at, viDid{}, true
}

// stopRecording ends active macro recording and stores its keystrokes (excluding the closing 'q'), appending on uppercase registers.
func (v *vi) stopRecording() {
	ks := v.recorded
	if len(ks) > 0 {
		ks = ks[:len(ks)-1]
	}
	text := make([]rune, len(ks))
	for i, k := range ks {
		text[i] = rune(k)
	}
	name := v.rec
	v.rec, v.recorded = 0, nil
	if v.regs == nil {
		v.regs = map[rune]viReg{}
	}
	if unicode.IsUpper(name) {
		name = unicode.ToLower(name)
		text = append([]rune(v.regs[name].text), text...)
	}
	v.regs[name] = viReg{text: string(text)}
}

// viRegister reports whether r is a valid '"' register name.
func viRegister(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`"-_+*./`, r)
}

// viRecordable reports whether r is a valid macro recording register for 'q'.
func viRecordable(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '"'
}

// read returns register contents for r, or false if empty or delegated to the system clipboard (also serves '.' and '/').
func (v *vi) read(name rune) (viReg, bool) {
	switch {
	case name == 0:
		name = '"'
	case name >= 'A' && name <= 'Z':
		name = unicode.ToLower(name)
	case name == '.':
		return viReg{text: v.inserted}, v.inserted != ""
	case name == '/':
		return viReg{text: string(v.search.text)}, len(v.search.text) > 0
	case name == '_' || name == '+' || name == '*':
		return viReg{}, false
	}
	r, ok := v.regs[name]
	return r, ok && r.text != ""
}

// store saves yanked or deleted text to register name (appending on uppercase), routing default deletes to '1'-'9' or '-'
// and returning clipboard copies when targeting '+'/'*'. Returns false for read-only registers.
func (v *vi) store(name rune, r viReg, yank, special bool) (viDid, bool) {
	if v.regs == nil {
		v.regs = map[rune]viReg{}
	}
	var did viDid
	switch {
	case name == '_':
		return did, true
	case name == '.' || name == '/':
		return did, false
	case name == '+' || name == '*':
		did.copy, did.copied = r.text, true
	case name >= 'A' && name <= 'Z':
		low := unicode.ToLower(name)
		was := v.regs[low]
		if was.lines || r.lines {
			r = viReg{text: viLined(was.text) + viLined(r.text), lines: true}
		} else {
			r.text = was.text + r.text
		}
		v.regs[low] = r
	case name != 0 && name != '"':
		v.regs[name] = r
	case yank:
		v.regs['0'] = r
	default:
		lined := r.lines || strings.Contains(r.text, "\n")
		if lined || special {
			for i := '9'; i > '1'; i-- {
				v.regs[i] = v.regs[i-1]
			}
			v.regs['1'] = r
		}
		if !lined {
			v.regs['-'] = r
		}
	}
	v.regs['"'] = r
	return did, true
}

// viLined reports whether text ends with a newline, indicating linewise register contents.
func viLined(text string) string {
	if text == "" || strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

// object applies an i/a text object target for an operator or extends/creates a visual selection.
func (v *vi) object(t []rune, at int, around bool, k viKey) ([]rune, int, viDid, bool) {
	n, _ := v.cmd.count()
	r, ok := viObject(t, at, around, k, n)
	if !v.visual() {
		if !ok {
			return v.fail(t, at)
		}
		if r.kind == viExclusive {
			r = viAdjust(t, r)
		}
		return v.operate(t, at, r, false)
	}
	a, b := min(v.anchor, at), max(v.anchor, at)
	if ok && a < b && r.from >= a && viLast(r) <= b {
		if k == 'w' || k == 'W' || k == 'p' {
			r, ok = viObject(t, min(b+1, len(t)), around, k, n)
			r.from = a
		} else {
			r, ok = viObject(t, at, around, k, n+1)
		}
	}
	if !ok {
		return v.fail(t, at)
	}
	if r.kind == viLinewise {
		v.mode = viVisualLine
	}
	v.anchor = r.from
	v.cmd = viCmd{}
	return t, viLast(r), viDid{}, true
}

// viLast returns the final rune offset covered by range r.
func viLast(r viRange) int {
	if r.kind == viExclusive && r.to > r.from {
		return r.to - 1
	}
	return r.to
}

// viObject resolves a text object span (word, WORD, paragraph, quotes, or brackets), optionally including surrounding delimiters/space.
func viObject(t []rune, at int, around bool, k viKey, n int) (viRange, bool) {
	switch k {
	case 'w', 'W':
		return viWordObject(t, at, n, around, k == 'W')
	case 'p':
		return viParagraphObject(t, at, n, around)
	case '"', '\'', '`':
		return viQuoteObject(t, at, rune(k), around, n)
	case '(', ')', 'b':
		return viBlockObject(t, at, '(', ')', n, around)
	case '[', ']':
		return viBlockObject(t, at, '[', ']', n, around)
	case '{', '}', 'B':
		return viBlockObject(t, at, '{', '}', n, around)
	case '<', '>':
		return viBlockObject(t, at, '<', '>', n, around)
	}
	return viRange{}, false
}

// choose enters visual or visual-line mode anchored at the cursor.
func (v *vi) choose(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	v.mode, v.anchor = viVisual, at
	if k == 'V' {
		v.mode = viVisualLine
	}
	return v.done(t, at)
}

// reselect restores the last visual selection for 'gv'.
func (v *vi) reselect(t []rune, at int) ([]rune, int, viDid, bool) {
	if !v.chosen.ok {
		return v.fail(t, at)
	}
	v.mode, v.anchor = v.chosen.mode, min(v.chosen.anchor, len(t))
	return v.done(t, min(v.chosen.at, len(t)))
}

// unselect exits visual mode back to normal mode while saving the selection for 'gv'.
func (v *vi) unselect(t []rune, at int) ([]rune, int, viDid, bool) {
	v.leaveSelection(at)
	return v.done(t, viHeld(t, at))
}

// leaveSelection saves the current visual selection for 'gv' and exits to normal mode.
func (v *vi) leaveSelection(at int) {
	if v.visual() {
		v.chosen = viChosen{ok: true, mode: v.mode, anchor: v.anchor, at: at}
	}
	v.mode = viNormal
	v.cmd = viCmd{}
}

// selection returns the active visual characterwise or linewise range.
func (v *vi) selection(t []rune, at int) viRange {
	r := viRange{from: min(v.anchor, at), to: max(v.anchor, at), kind: viInclusive}
	if v.mode == viVisualLine {
		r.kind = viLinewise
	}
	r.from, r.to = min(r.from, len(t)), min(r.to, len(t))
	return r
}

// ends returns visual selection highlight endpoints (near start to exclusive far end) matching characterwise or linewise mode.
func (v *vi) ends(t []rune, at int) (int, int) {
	anchor := min(v.anchor, len(t))
	at = min(at, len(t))
	if v.mode == viVisualLine {
		if viLine(t, at) >= viLine(t, anchor) {
			return viLineStart(t, anchor), viLineEnd(t, at)
		}
		return viLineEnd(t, anchor), viLineStart(t, at)
	}
	if at >= anchor {
		return anchor, min(at+1, len(t))
	}
	return min(anchor+1, len(t)), at
}

// visualSteps encodes repeatable keystrokes corresponding to the selection size, count, and command keys.
func (v *vi) visualSteps(t []rune, at int) []viQueued {
	a, b := min(v.anchor, at), max(v.anchor, at)
	a, b = min(a, len(t)), min(b, len(t))
	la, lb := viLine(t, a), viLine(t, b)
	var steps []viQueued
	if v.mode == viVisualLine {
		steps = append(steps, viQueued{k: 'V'})
		if lb > la {
			steps = append(append(steps, viDigits(lb-la)...), viQueued{k: 'j'})
		}
	} else {
		steps = append(steps, viQueued{k: 'v'})
		if lb > la {
			steps = append(append(steps, viDigits(lb-la)...), viQueued{k: 'j'}, viQueued{k: '0'})
		}
		switch col := b - viLineStart(t, b); {
		case b == viLineEnd(t, b) && col > 0:
			steps = append(steps, viQueued{k: '$'})
		case lb > la && col > 0:
			steps = append(append(steps, viDigits(col)...), viQueued{k: 'l'})
		case lb == la && b > a:
			steps = append(append(steps, viDigits(b-a)...), viQueued{k: 'l'})
		}
	}
	if n, counted := v.cmd.count(); counted {
		steps = append(steps, viDigits(n)...)
	}
	return append(steps, v.cmd.keys...)
}

// viDigits converts count n into keystrokes.
func viDigits(n int) []viQueued {
	var out []viQueued
	for _, d := range strconv.Itoa(n) {
		out = append(out, viQueued{k: viKey(d)})
	}
	return out
}

// viSplice returns text with rune slice [a, b) replaced by put.
func viSplice(t []rune, a, b int, put []rune) []rune {
	out := make([]rune, 0, len(t)-(b-a)+len(put))
	out = append(out, t[:a]...)
	out = append(out, put...)
	return append(out, t[b:]...)
}

// viCut returns the [a, b) span covering full lines including trailing newline (or leading newline on the last line).
func viCut(t []rune, a, b int) (int, int) {
	switch {
	case b < len(t):
		return a, b + 1
	case a > 0:
		return a - 1, b
	}
	return a, b
}

// viCase transforms rune r according to operator op ('~' swap, 'u' lower, 'U' upper).
func viCase(op string, r rune) rune {
	switch {
	case op == "gu":
		return unicode.ToLower(r)
	case op == "gU", unicode.IsLower(r):
		return unicode.ToUpper(r)
	}
	return unicode.ToLower(r)
}

// viBlank reports whether r is horizontal whitespace.
func viBlank(r rune) bool { return r == ' ' || r == '\t' }

// viLineStart returns the rune offset of the start of the line containing at.
func viLineStart(t []rune, at int) int {
	for at > 0 && t[at-1] != '\n' {
		at--
	}
	return at
}

// viLineEnd returns the rune offset of the line break ending the line containing at, or len(text) on the last line.
func viLineEnd(t []rune, at int) int {
	for at < len(t) && t[at] != '\n' {
		at++
	}
	return at
}

// viLineLast returns the rune offset of the last rune on the line containing at, or line start if empty.
func viLineLast(t []rune, at int) int { return max(viLineStart(t, at), viLineEnd(t, at)-1) }

// viHeld clamps at onto a valid normal-mode cursor rune on its line.
func viHeld(t []rune, at int) int {
	at = min(max(at, 0), len(t))
	return min(at, viLineLast(t, at))
}

// viLine returns the 0-based line number containing at.
func viLine(t []rune, at int) int {
	n := 0
	for _, r := range t[:min(at, len(t))] {
		if r == '\n' {
			n++
		}
	}
	return n
}

// viLines returns the total line count in text.
func viLines(t []rune) int { return viLine(t, len(t)) + 1 }

// viLineAt returns the start offset of line n, or the last line start if n exceeds line count.
func viLineAt(t []rune, n int) int {
	at := 0
	for ; n > 0; n-- {
		end := viLineEnd(t, at)
		if end == len(t) {
			break
		}
		at = end + 1
	}
	return at
}

// viEmpty reports whether at sits on an empty line.
func viEmpty(t []rune, at int) bool {
	return at == viLineStart(t, at) && (at == len(t) || t[at] == '\n')
}

// viFirst returns the offset of the first non-blank rune on the line containing at, or its last character if blank.
func viFirst(t []rune, at int) int {
	s, e := viLineStart(t, at), viLineEnd(t, at)
	i := s
	for i < e && viBlank(t[i]) {
		i++
	}
	if i == e {
		return max(s, e-1)
	}
	return i
}

// viInIndent reports whether only blanks precede at on its line (including at when extra == 1).
func viInIndent(t []rune, at, extra int) bool {
	s, e := viLineStart(t, at), viLineEnd(t, at)
	i := s
	for i < e && viBlank(t[i]) {
		i++
	}
	return i-s >= at-s+extra
}

// viAdjust adjusts an exclusive range ending at the start of a following line to end at the previous line's end
// (promoting to linewise when starting inside indentation), matching vim.
func viAdjust(t []rune, r viRange) viRange {
	if r.kind != viExclusive || r.to <= r.from || r.to != viLineStart(t, r.to) || viLine(t, r.from) == viLine(t, r.to) {
		return r
	}
	if viInIndent(t, r.from, 0) {
		return viRange{from: r.from, to: r.to - 1, kind: viLinewise}
	}
	return viRange{from: r.from, to: r.to - 1, kind: viExclusive}
}

// viClass classifies runes for word motions (0 whitespace/EOF, 1 punctuation, 2 word, plus script/symbol classes).
// WORD mode treats all non-whitespace runes as class 1.
func viClass(t []rune, at int, big bool) int {
	if at >= len(t) || at < 0 {
		return 0
	}
	r := t[at]
	switch {
	case unicode.IsSpace(r):
		return 0
	case big:
		return 1
	case unicode.Is(unicode.Han, r):
		return 0x4e00
	case unicode.Is(unicode.Hiragana, r):
		return 0x3040
	case unicode.Is(unicode.Katakana, r):
		return 0x30a0
	case unicode.Is(unicode.Hangul, r):
		return 0xac00
	case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
		return 2
	case r > 0xff && unicode.Is(unicode.So, r):
		return 3
	}
	return 1
}

// viInc advances at by one rune using vim's cursor rules, returning step kind (0 inline, 1 next line, 2 line end, -1 EOF).
func viInc(t []rune, at int) (int, int) {
	switch {
	case at >= len(t):
		return at, -1
	case t[at] == '\n':
		return at + 1, 1
	case at+1 == len(t) || t[at+1] == '\n':
		return at + 1, 2
	}
	return at + 1, 0
}

// viDec steps at back by one rune (0 inline, 1 previous line end, -1 start of text).
func viDec(t []rune, at int) (int, int) {
	switch {
	case at <= 0:
		return 0, -1
	case t[at-1] == '\n':
		return at - 1, 1
	}
	return at - 1, 0
}

// viIncl steps forward across non-empty line endings like viInc.
func viIncl(t []rune, at int) (int, int) {
	at, r := viInc(t, at)
	if r >= 1 && at > viLineStart(t, at) {
		at, r = viInc(t, at)
	}
	return at, r
}

// viDecl steps backward onto the last rune of non-empty previous lines like viDec.
func viDecl(t []rune, at int) (int, int) {
	at, r := viDec(t, at)
	if r == 1 && at > viLineStart(t, at) {
		at, r = viDec(t, at)
	}
	return at, r
}

// viWordForward moves at forward across n words (w/W); operator-pending stop ends the final word at line end.
func viWordForward(t []rune, at, n int, big, stop bool) (int, bool) {
	for n > 0 {
		n--
		class := viClass(t, at, big)
		next, r := viInc(t, at)
		if r == -1 {
			return at, false
		}
		at = next
		if r >= 1 && stop && n == 0 {
			return at, true
		}
		if class != 0 {
			for viClass(t, at, big) == class {
				if at, r = viInc(t, at); r == -1 || r >= 1 && stop && n == 0 {
					return at, true
				}
			}
		}
		for viClass(t, at, big) == 0 && !viEmpty(t, at) {
			if at, r = viInc(t, at); r == -1 || r >= 1 && stop && n == 0 {
				return at, true
			}
		}
	}
	return at, true
}

// viWordEnd moves at to the end of the nth word (e/E), preserving current word end for cw and stopping on empty lines.
func viWordEnd(t []rune, at, n int, big, stop, empty bool) (int, bool) {
	for n > 0 {
		n--
		class := viClass(t, at, big)
		next, r := viInc(t, at)
		if r == -1 {
			return at, false
		}
		at = next
		landed := false
		switch {
		case class != 0 && viClass(t, at, big) == class:
			if at, r = viSkip(t, at, class, big); r == -1 {
				return at, false
			}
		case !stop || class == 0:
			for viClass(t, at, big) == 0 && !landed {
				if empty && viEmpty(t, at) {
					landed = true
				} else if at, r = viInc(t, at); r == -1 {
					return at, false
				}
			}
			if !landed {
				if at, r = viSkip(t, at, viClass(t, at, big), big); r == -1 {
					return at, false
				}
			}
		}
		if !landed {
			at, _ = viDec(t, at)
		}
		stop = false
	}
	return at, true
}

// viSkip advances at past runes matching class c, returning -1 on EOF.
func viSkip(t []rune, at, class int, big bool) (int, int) {
	r := 0
	for viClass(t, at, big) == class {
		if at, r = viInc(t, at); r == -1 {
			return at, -1
		}
	}
	return at, r
}

// viWordBack moves at backward across n words (b/B).
func viWordBack(t []rune, at, n int, big bool) (int, bool) {
	for n > 0 {
		n--
		next, r := viDec(t, at)
		if r == -1 {
			return at, false
		}
		at = next
		landed := false
		for viClass(t, at, big) == 0 && !landed {
			if viEmpty(t, at) {
				landed = true
			} else if at, r = viDec(t, at); r == -1 {
				return at, true
			}
		}
		if !landed {
			for class := viClass(t, at, big); viClass(t, at, big) == class; {
				if at, r = viDec(t, at); r == -1 {
					return at, true
				}
			}
			at, _ = viInc(t, at)
		}
	}
	return at, true
}

// viWordEndBack moves at backward to the end of the nth preceding word (ge/gE).
func viWordEndBack(t []rune, at, n int, big bool) (int, bool) {
	for n > 0 {
		n--
		class := viClass(t, at, big)
		next, r := viDec(t, at)
		if r == -1 {
			return at, false
		}
		at = next
		if class != 0 {
			for viClass(t, at, big) == class {
				if at, r = viDec(t, at); r == -1 {
					return at, true
				}
			}
		}
		for viClass(t, at, big) == 0 && !viEmpty(t, at) {
			if at, r = viDec(t, at); r == -1 {
				return at, true
			}
		}
	}
	return at, true
}

// viStep moves vertically or horizontally using arrow/Home/End style rules.
func viStep(t []rune, at int, k viKey) int {
	ls, le := viLineStart(t, at), viLineEnd(t, at)
	switch k {
	case viLeft:
		return max(at-1, ls)
	case viRight:
		return min(at+1, le)
	case viHome:
		return ls
	case viEnd:
		return le
	case viUp:
		if ls == 0 {
			return at
		}
		return min(viLineStart(t, ls-1)+at-ls, ls-1)
	case viDown:
		if le == len(t) {
			return at
		}
		return min(le+1+at-ls, viLineEnd(t, le+1))
	}
	return at
}

// viFindChar finds the nth occurrence of c on the line (f/F/t/T); again skips an adjacent match when repeating via ';'/','.
func viFindChar(t []rune, at int, kind, c rune, n int, again bool) (int, viKind, bool) {
	ls, le := viLineStart(t, at), viLineEnd(t, at)
	forward := kind == 'f' || kind == 't'
	till := kind == 't' || kind == 'T'
	stop := !(again && till && n == 1)
	i := at
	for ; n > 0; n-- {
		for {
			if forward {
				i++
			} else {
				i--
			}
			if i < ls || i >= le {
				return at, viExclusive, false
			}
			if t[i] == c && stop {
				break
			}
			stop = true
		}
	}
	switch {
	case till && forward:
		i--
	case till:
		i++
	}
	if forward {
		return i, viInclusive, true
	}
	return i, viExclusive, true
}

// viPartner finds the matching bracket partner for round, square, or curly brackets at at.
func viPartner(t []rune, at int) (int, bool) {
	pairs := map[rune]rune{'(': ')', '[': ']', '{': '}', ')': '(', ']': '[', '}': '{'}
	open := t[at]
	other, step := pairs[open], 1
	if open == ')' || open == ']' || open == '}' {
		step = -1
	}
	depth := 0
	for i := at; i >= 0 && i < len(t); i += step {
		switch t[i] {
		case open:
			depth++
		case other:
			if depth--; depth == 0 {
				return i, true
			}
		}
	}
	return at, false
}

// viParagraph moves over n paragraphs ('}'/'{') to the next blank line or the last rune at EOF.
func viParagraph(t []rune, at, n int, forward bool) (int, viKind, bool) {
	lines, curr := viLines(t), viLine(t, at)
	dir := -1
	if forward {
		dir = 1
	}
	empty := func(line int) bool { return viEmpty(t, viLineAt(t, line)) }
	for n > 0 {
		n--
		skipped := false
		for first := true; ; first = false {
			if !empty(curr) {
				skipped = true
			}
			if !first && skipped && empty(curr) {
				break
			}
			if next := curr + dir; next >= 0 && next < lines {
				curr = next
				continue
			}
			if n > 0 {
				return at, viExclusive, false
			}
			break
		}
	}
	start := viLineAt(t, curr)
	if end := viLineEnd(t, start); forward && curr == lines-1 && end > start {
		return end - 1, viInclusive, true
	}
	return start, viExclusive, true
}

// viWordAt extracts the word or symbol run at/after the cursor on the current line for '*'/'#'.
func viWordAt(t []rune, at int) ([]rune, int, bool, bool) {
	ls, le := viLineStart(t, at), viLineEnd(t, at)
	for _, keyword := range []bool{true, false} {
		i := at
		for i < le && (keyword && viClass(t, i, false) < 2 || !keyword && viClass(t, i, false) == 0) {
			i++
		}
		if i == le {
			continue
		}
		class := viClass(t, i, false)
		s, e := i, i
		for s > ls && viClass(t, s-1, false) == class {
			s--
		}
		for e < le && viClass(t, e, false) == class {
			e++
		}
		return slices.Clone(t[s:e]), s, keyword && class == 2, true
	}
	return nil, at, false, false
}

// viSeek finds the nth match of q from at with wrap-around and optional whole-word matching.
func viSeek(t []rune, at int, q []rune, back, whole bool, n int) (int, bool) {
	if len(q) == 0 || len(t) == 0 {
		return at, false
	}
	for ; n > 0; n-- {
		found := false
		for step := 1; step <= len(t) && !found; step++ {
			i := at + step
			if back {
				i = at - step
			}
			if i = (i%len(t) + len(t)) % len(t); viMatch(t, i, q, whole) {
				at, found = i, true
			}
		}
		if !found {
			return at, false
		}
	}
	return at, true
}

// viMatch reports whether q matches at index i, optionally enforcing word boundaries.
func viMatch(t []rune, i int, q []rune, whole bool) bool {
	end := i + len(q)
	if end > len(t) || !slices.Equal(t[i:end], q) {
		return false
	}
	return !whole || (i == 0 || viClass(t, i-1, false) < 2) && (end == len(t) || viClass(t, end, false) < 2)
}

// viWordObject resolves iw/aw/iW/aW text object spans.
func viWordObject(t []rune, at, n int, around, big bool) (viRange, bool) {
	start := min(at, len(t))
	for class := viClass(t, start, big); start > viLineStart(t, at) && viClass(t, start-1, big) == class; {
		start--
	}
	pos, white, inclusive := start, false, true
	if (viClass(t, start, big) == 0) == around {
		to, ok := viWordEnd(t, start, 1, big, true, true)
		if !ok {
			return viRange{}, false
		}
		pos = to
	} else {
		to, _ := viWordForward(t, start, 1, big, true)
		if to == viLineStart(t, to) {
			to, _ = viDecl(t, to)
		} else {
			to--
		}
		pos, white = to, around
	}
	for n--; n > 0; n-- {
		inclusive = true
		next, r := viIncl(t, pos)
		if r == -1 {
			return viRange{}, false
		}
		pos = next
		if around != (viClass(t, pos, big) == 0) {
			to, ok := viWordForward(t, pos, 1, big, true)
			if !ok && n > 1 {
				return viRange{}, false
			}
			if pos = to; pos == viLineStart(t, pos) {
				inclusive = false
			} else {
				pos--
			}
		} else {
			to, ok := viWordEnd(t, pos, 1, big, true, true)
			if !ok {
				return viRange{}, false
			}
			pos = to
		}
	}
	if white && (viClass(t, pos, big) != 0 || pos == viLineStart(t, pos) && !inclusive) && start > viLineStart(t, start) {
		// When no trailing blanks follow, include preceding blanks (excluding line indentation).
		s := start - 1
		for class := viClass(t, s, big); s > viLineStart(t, s) && viClass(t, s-1, big) == class; {
			s--
		}
		if viClass(t, s, big) == 0 && s > viLineStart(t, s) {
			start = s
		}
	}
	kind := viExclusive
	if inclusive {
		kind = viInclusive
	}
	return viRange{from: start, to: pos, kind: kind}, true
}

// viParagraphObject resolves ip/ap text object spans.
func viParagraphObject(t []rune, at, n int, around bool) (viRange, bool) {
	lines := viLines(t)
	white := func(line int) bool {
		s := viLineAt(t, line)
		for i := s; i < viLineEnd(t, s); i++ {
			if !viBlank(t[i]) {
				return false
			}
		}
		return true
	}
	empty := func(line int) bool { return viEmpty(t, viLineAt(t, line)) }
	start := viLine(t, at)
	front := white(start)
	for start > 0 && (front && white(start-1) || !front && !white(start-1) && !empty(start)) {
		start--
	}
	end := start
	for end < lines && white(end) {
		end++
	}
	end--
	i := n
	if !around && front {
		i--
	}
	for ; i > 0; i-- {
		if end == lines-1 {
			return viRange{}, false
		}
		gap := !around && white(end+1)
		if around || !gap {
			for end++; end < lines-1 && !white(end+1) && !empty(end+1); end++ {
			}
		}
		if i == 1 && front && around {
			break
		}
		if around || gap {
			for end < lines-1 && white(end+1) {
				end++
			}
		}
	}
	if !front && !white(end) && around {
		for start > 0 && white(start-1) {
			start--
		}
	}
	return viRange{from: viLineAt(t, start), to: viLineAt(t, end), kind: viLinewise}, true
}

// viQuoteObject resolves i"/a" and similar quote text object spans on the cursor line.
func viQuoteObject(t []rune, at int, q rune, around bool, n int) (viRange, bool) {
	ls := viLineStart(t, at)
	line := t[ls:viLineEnd(t, at)]
	col := at - ls
	next := func(from int, escape bool) int {
		for i := from; i < len(line); i++ {
			switch {
			case escape && line[i] == '\\':
				i++
			case line[i] == q:
				return i
			}
		}
		return -1
	}
	var first, last int
	if col < len(line) && line[col] == q {
		for end := 0; ; end = last + 1 {
			if first = next(end, false); first < 0 || first > col {
				return viRange{}, false
			}
			if last = next(first+1, true); last < 0 {
				return viRange{}, false
			}
			if col <= last {
				break
			}
		}
	} else {
		first = col
		for first > 0 {
			first--
			k := 0
			for first-k > 0 && line[first-k-1] == '\\' {
				k++
			}
			if k%2 == 1 {
				first -= k
			} else if line[first] == q {
				break
			}
		}
		if first >= len(line) || line[first] != q {
			if first = next(first, false); first < 0 {
				return viRange{}, false
			}
		}
		if last = next(first+1, true); last < 0 {
			return viRange{}, false
		}
	}
	if around {
		if last+1 < len(line) && viBlank(line[last+1]) {
			for last+1 < len(line) && viBlank(line[last+1]) {
				last++
			}
		} else {
			for first > 0 && viBlank(line[first-1]) {
				first--
			}
		}
	}
	if !around && n < 2 {
		return viRange{from: ls + first + 1, to: ls + last, kind: viExclusive}, true
	}
	return viRange{from: ls + first, to: ls + last, kind: viInclusive}, true
}

// viBlockObject resolves i(/a( and similar bracket pair spans (keeping indented closing brackets and opening newlines outside inner blocks).
func viBlockObject(t []rune, at int, open, close rune, n int, around bool) (viRange, bool) {
	cur, start := at, -1
	if cur < len(t) && t[cur] == open {
		cur++
	}
	for ; n > 0; n-- {
		p, ok := viUnclosed(t, cur, open, close, false)
		if !ok {
			break
		}
		start, cur = p, p
	}
	if start < 0 {
		return viRange{}, false
	}
	end, ok := viUnclosed(t, start, open, close, true)
	if !ok {
		return viRange{}, false
	}
	if around {
		return viRange{from: start, to: end, kind: viInclusive}, true
	}
	from, _ := viIncl(t, start)
	sol := end == viLineStart(t, end)
	to, _ := viDecl(t, end)
	for viInIndent(t, to, 1) {
		sol = true
		var r int
		if to, r = viDecl(t, to); r != 0 {
			break
		}
	}
	switch {
	case sol:
		to, _ = viIncl(t, to)
		return viRange{from: from, to: to, kind: viExclusive}, true
	case from <= to:
		return viRange{from: from, to: to, kind: viInclusive}, true
	}
	return viRange{from: from, to: from, kind: viExclusive}, true
}

// viUnclosed locates the nearest unmatched opening bracket before at or closing bracket after at.
func viUnclosed(t []rune, at int, open, close rune, forward bool) (int, bool) {
	depth := 0
	if forward {
		for i := at + 1; i < len(t); i++ {
			switch t[i] {
			case open:
				depth++
			case close:
				if depth == 0 {
					return i, true
				}
				depth--
			}
		}
		return at, false
	}
	for i := min(at, len(t)) - 1; i >= 0; i-- {
		switch t[i] {
		case close:
			depth++
		case open:
			if depth == 0 {
				return i, true
			}
			depth--
		}
	}
	return at, false
}

// viActions maps keymap action IDs to their corresponding viKey values, built on first use.
var viActions = sync.OnceValue(func() map[string]viKey {
	return map[string]viKey{
		"vi.escape": viEsc, "vi.redo": viRedo, "composer.send": viEnter, "text.delete.back": viBack, "text.delete.forward": viDelete,
		"text.newline": viNewline, "text.left": viLeft, "text.right": viRight, "composer.up": viUp, "composer.down": viDown,
		"text.line.start": viHome, "text.line.end": viEnd,
	}
})

// viKey dispatches a typed rune as a vi command when vi mode is active outside insert mode.
func (c *Composer) viKey(msg tea.KeyPressMsg) tea.Cmd {
	var cmds []tea.Cmd
	for _, k := range viKeys(msg.Text) {
		cmds = append(cmds, c.viPress(k))
	}
	return tea.Batch(cmds...)
}

// viAction dispatches named vi actions (Esc/redo in insert mode, commands elsewhere),
// returning false for standard editor actions that run directly and sync visual state afterward.
func (c *Composer) viAction(id string) (tea.Cmd, bool) {
	v := &c.vi
	if !v.on || c.stash.Opened() || c.Completing() {
		return nil, false
	}
	k, named := viActions()[id]
	moves := k >= viUp && k <= viEnd && k != viDelete
	if v.mode == viInsert {
		switch {
		case k == viEsc || k == viRedo:
			return c.viPress(k), true
		case named:
			v.note(k)
		}
		if moves {
			// Split insert undo grouping on cursor movement so subsequent typing starts a new repeatable insert.
			c.viSettle()
			v.typing.ok = false
		}
		return nil, false
	}
	switch {
	case !named:
		v.cmd = viCmd{}
		return nil, false
	case k == viEnter && v.cmd.asking == 0 && v.cmd.wait == 0:
		v.note(k)
		return nil, false
	case moves && v.mode == viNormal && !v.pending():
		v.note(k)
		return nil, false
	}
	return c.viPress(k), true
}

// viPress runs key through the vi state machine and applies the result to the composer.
func (c *Composer) viPress(k viKey) tea.Cmd {
	return c.viApply(func(t []rune, at int) ([]rune, int, viDid) { return c.vi.press(t, at, k) })
}

// viApply applies vi command results (text/cursor updates, undo/redo grouping, clipboard, messages, sends, and visual selection).
func (c *Composer) viApply(run func(t []rune, at int) ([]rune, int, viDid)) tea.Cmd {
	v := &c.vi
	var cmds []tea.Cmd
	for {
		before := c.snap()
		was := v.mode
		out, at, did := run([]rune(before.value), c.viCursor(before))
		if value := string(out); value != before.value {
			c.restore(composerSnap{value: value, cursor: at})
		} else if !v.visual() && at != before.cursor {
			c.place(at)
		}
		c.tracked(before)
		if was != v.mode && (was == viInsert || was == viReplace) {
			c.viSettle()
		}
		if v.mode != viInsert {
			c.comp = nil
		}
		cmds = append(cmds, c.viFollow(did))
		c.viDraw(at, did)
		if (did.do == viDoUndo || did.do == viDoRedo) && len(v.queue) > 0 {
			run = v.run
			continue
		}
		break
	}
	c.follow()
	return tea.Batch(append(cmds, c.persist())...)
}

// viFollow performs non-text vi side effects (clipboard copy, search miss notice, send, undo/redo, or paste).
func (c *Composer) viFollow(did viDid) tea.Cmd {
	var cmds []tea.Cmd
	if did.copied {
		n := strings.Count(strings.TrimSuffix(did.copy, "\n"), "\n") + 1
		cmds = append(cmds, clip.Copy(did.copy), wm.Notify(lang.N(n, "Copied %d line.", "Copied %d lines.", n), wm.Success))
	}
	if did.missed != "" {
		cmds = append(cmds, wm.Notify(lang.T("No match for %s.", did.missed), wm.Info))
	}
	switch did.do {
	case viDoSend:
		cmds = append(cmds, c.Send())
	case viDoUndo:
		for range max(did.n, 1) {
			c.swap(&c.undo, &c.redo)
		}
	case viDoRedo:
		for range max(did.n, 1) {
			c.swap(&c.redo, &c.undo)
		}
	case viDoPaste:
		cmds = append(cmds, c.paste(max(did.n, 1), c.viPasted))
	}
	return tea.Batch(cmds...)
}

// viPasted updates cursor position after an async clipboard paste and drains queued macro steps.
func (c *Composer) viPasted(before composerSnap) tea.Cmd {
	v := &c.vi
	v.waiting = false
	if !v.on {
		return nil
	}
	if v.mode == viNormal {
		value := c.ta.Value()
		if start, end := inserted(before.value, value); end > start {
			at := end - 1
			if strings.ContainsRune(string([]rune(value)[start:end]), '\n') {
				at = start
			}
			c.place(at)
		}
	}
	if len(v.queue) == 0 {
		return nil
	}
	return c.viApply(v.run)
}

// viCursor returns the active vi cursor rune offset, resolving visual mode state against external textarea selection changes.
func (c *Composer) viCursor(now composerSnap) int {
	v := &c.vi
	if !v.visual() {
		return now.cursor
	}
	if v.drawn.ok && v.drawn.value == now.value && v.drawn.far == now.cursor {
		return v.at
	}
	v.leaveSelection(v.at)
	v.drawn.ok = false
	c.ta.ClearSelection()
	return now.cursor
}

// viDraw synchronizes visual mode selection onto the underlying textarea by driving selection key bindings.
func (c *Composer) viDraw(at int, did viDid) {
	v := &c.vi
	if !v.visual() {
		if v.drawn.ok {
			v.drawn.ok = false
			c.ta.ClearSelection()
		}
		return
	}
	v.at = at
	value := c.ta.Value()
	if d := v.drawn; !d.ok || d.value != value || d.near != did.near || c.snap().cursor != d.far {
		c.ta.ClearSelection()
		c.place(did.near)
		v.drawn = viDrawn{ok: true, value: value, near: did.near, far: did.near}
	}
	steps := did.far - v.drawn.far
	if steps == 0 {
		return
	}
	held := c.ta.KeyMap
	c.ta.KeyMap = textarea.KeyMap{
		SelectCharacterForward:  key.NewBinding(key.WithKeys("shift+right")),
		SelectCharacterBackward: key.NewBinding(key.WithKeys("shift+left")),
	}
	press := keys.Press("shift+right")
	if steps < 0 {
		press, steps = keys.Press("shift+left"), -steps
	}
	for range steps {
		c.ta, _ = c.ta.Update(press)
	}
	c.ta.KeyMap = held
	v.drawn.far = c.snap().cursor
}

// viSelected converts an external textarea selection created outside insert mode into visual mode.
func (c *Composer) viSelected() {
	v := &c.vi
	start, end, ok := c.ta.Selection()
	if !ok {
		return
	}
	value := c.ta.Value()
	from, to := viOffset(value, start), viOffset(value, end)
	v.cmd = viCmd{}
	if v.mode != viVisualLine {
		v.mode = viVisual
	}
	v.anchor, v.at = from, max(to-1, from)
	if c.snap().cursor == from {
		v.anchor, v.at = max(to-1, from), from
	}
	v.drawn.ok = false
	near, far := v.ends([]rune(value), v.at)
	c.viDraw(v.at, viDid{near: near, far: far})
}

// viOffset maps a textarea Position (row, column) to a rune offset.
func viOffset(value string, p textarea.Position) int {
	at := 0
	for i, line := range strings.Split(value, "\n") {
		if i == p.Row {
			return at + min(p.Col, len([]rune(line)))
		}
		at += len([]rune(line)) + 1
	}
	return len([]rune(value))
}

// viPointed handles pointer presses in vi mode (commits insert/replace tracking or enters visual mode on drag).
func (c *Composer) viPointed() {
	v := &c.vi
	switch {
	case !v.on:
	case v.mode == viInsert:
		c.viSettle()
		v.typing.ok = false
	case v.mode == viReplace:
		v.typing = viTyping{ok: true, times: 1, keys: []viQueued{{k: 'R'}}}
	default:
		c.viHold()
	}
}

// viHold reconciles vi state after direct textarea edits/selections and clamps the normal-mode caret onto a valid character.
func (c *Composer) viHold() {
	v := &c.vi
	if !v.on || c.search != nil || v.mode == viInsert || v.mode == viReplace {
		return
	}
	now := c.snap()
	if v.visual() && v.drawn.ok && v.drawn.value == now.value && v.drawn.far == now.cursor {
		return
	}
	if c.ta.HasSelection() {
		c.viSelected()
		return
	}
	if v.visual() {
		v.leaveSelection(v.at)
		v.drawn.ok = false
	}
	if held := viHeld([]rune(now.value), now.cursor); held != now.cursor {
		c.place(held)
	}
}

// viSettle collapses edits made during an insert or replace session into a single undo snapshot.
func (c *Composer) viSettle() {
	if v := &c.vi; v.marked {
		if keep := max(v.mark, 0) + 1; keep < len(c.undo) {
			clear(c.undo[keep:])
			c.undo = c.undo[:keep]
		}
	}
	c.vi.marked = false
}

// viSwitch enables or disables vi mode, resetting to insert mode and canceling pending commands/macros when disabled.
func (c *Composer) viSwitch(on bool) {
	v := &c.vi
	if v.on == on {
		return
	}
	c.viBack()
	v.on, v.rec, v.recorded, v.queue, v.waiting = on, 0, nil, nil, false
}

// viBack resets vi mode to insert mode with no pending command (e.g. after sending).
func (c *Composer) viBack() {
	v := &c.vi
	if v.mode == viInsert || v.mode == viReplace {
		c.viSettle()
	}
	if v.drawn.ok {
		v.drawn.ok = false
		c.ta.ClearSelection()
	}
	v.mode, v.cmd, v.typing = viInsert, viCmd{}, viTyping{}
}

// viNote formats the mode label, active macro recording register, and pending command for the hint line above the input.
func (c *Composer) viNote() string {
	v := &c.vi
	head := v.word()
	if v.rec != 0 {
		head += " " + lang.T("recording @%s", string(v.rec))
	}
	if p := v.pend(); p != "" {
		head += " " + p
	}
	return head
}

// viCaret returns the caret coordinates within the wrapped search status line during '/' or '?' input.
func (c *Composer) viCaret() (int, int) {
	lead, room := space.Lead, paneLine(c.width)-space.Lead
	if room < 1 {
		lead, room = 0, paneLine(c.width)
	}
	rows := strings.Split(render.Wrap(c.viNote(), room), "\n")
	return min(lead+ansi.StringWidth(rows[len(rows)-1]), max(paneLine(c.width)-1, 0)), min(len(rows)-1, c.top-1)
}

// viShape returns the terminal cursor shape for the active vi mode (block, underline, bar, or default).
func (c *Composer) viShape(shape tea.CursorShape) tea.CursorShape {
	if !c.vi.on {
		return shape
	}
	switch c.vi.mode {
	case viNormal:
		return tea.CursorBlock
	case viReplace:
		return tea.CursorUnderline
	case viVisual, viVisualLine:
		return tea.CursorBar
	}
	return shape
}
