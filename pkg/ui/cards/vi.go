package cards

import (
	"slices"
	"strconv"
	"strings"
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

// viMode is the editing mode of a message box while vi keys are on
type viMode int

const (
	// viInsert types text the way the box does without vi keys
	viInsert viMode = iota
	// viNormal takes every typed key as a command
	viNormal
	// viReplace types over the text under the cursor
	viReplace
	// viVisual selects characters from the anchor to the cursor, and viVisualLine whole lines
	viVisual
	viVisualLine
)

// viKey is a key the vi keys take: a typed character, or one of the named keys below. A named key is a control character or a character
// from the private use area, so a macro keeps every key in a register's text and a register's text plays back as keys.
type viKey rune

const (
	viNewline viKey = '\n'
	viEnter   viKey = '\r'
	// viRedo is the redo key, ctrl+r
	viRedo viKey = 0x12
	viEsc  viKey = 0x1b
	// viBack is backspace
	viBack   viKey = 0x7f
	viUp     viKey = 0xf700
	viDown   viKey = 0xf701
	viLeft   viKey = 0xf702
	viRight  viKey = 0xf703
	viDelete viKey = 0xf728
	viHome   viKey = 0xf729
	viEnd    viKey = 0xf72b
)

// named reports whether the key is a named key rather than a typed character
func (k viKey) named() bool {
	switch k {
	case viNewline, viEnter, viRedo, viEsc, viBack:
		return true
	}
	return k >= viUp && k <= viEnd
}

// viKeys returns the keys that type the text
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
	// viToEnd is the column j and k keep after $: the end of every line
	viToEnd = 1 << 30
	// viMost is the largest count a command takes
	viMost = 1 << 16
	// viBudget is the most keys one press runs, so a macro that plays itself comes to an end
	viBudget = 1 << 16
)

// viDo is the work the box does for a key besides taking the text and the cursor
type viDo int

const (
	viDoNothing viDo = iota
	viDoSend
	viDoUndo
	viDoRedo
	viDoPaste
)

// viDid is what the box does after the vi keys took a key, besides taking the text and the cursor they return
type viDid struct {
	do viDo
	// n is the number of steps to undo or redo, or of copies to paste
	n int
	// copy is the text for the system clipboard while copied is true
	copy   string
	copied bool
	// near and far are the ends of the selection to show while a visual mode is on, as rune offsets: the selection starts at near and the
	// box's caret ends it at far
	near, far int
	// missed is a search that found nothing, for the notice
	missed string
}

// viReg is what a register holds: its text, and whether the text is whole lines, each ending with a line break
type viReg struct {
	text  string
	lines bool
}

// viQueued is one step waiting to run: a key, or text that goes in as typed while insert mode is on. auto is true for a step a macro or
// the repeat key queued rather than the user.
type viQueued struct {
	k    viKey
	text []rune
	auto bool
}

// viChange is the last change: the steps the repeat key plays again, its count (0 for none), and whether a visual selection made it, which
// keeps the count the selection's steps hold when it plays again
type viChange struct {
	steps  []viQueued
	n      int
	visual bool
}

// viTyping is an insert or a replace under way. An insert keeps the text and the cursor from when it began, the count of the command that
// began it and how many times its text goes in, the line that command opened ('o' or 'O', 0 for none), and the command's steps, which the
// repeat key plays before the text. A replace keeps the characters it typed over (-1 for one it added) and the keys typed so far.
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

// viCmd is the command half typed in normal or a visual mode
type viCmd struct {
	// n1 and n2 are the counts typed before the operator and after it, 0 for none
	n1, n2 int
	reg    rune
	op     string
	// wait is the key that waits for one more: '"', 'g', 'f', 'F', 't', 'T', 'r', 'q', '@', or 'i' and 'a' for a text object
	wait rune
	// asking is '/' or '?' while a search is typed, and query the text typed so far
	asking rune
	query  []rune
	// shown is what the line above the input shows of the command, and keys are the command's keys without its counts
	shown []rune
	keys  []viQueued
}

// count returns the command's count, the counts before and after its operator multiplied, and whether one was typed
func (c *viCmd) count() (int, bool) {
	return min(max(c.n1, 1)*max(c.n2, 1), viMost), c.n1 > 0 || c.n2 > 0
}

// digit takes a count digit, and reports false for a key that is no digit of a count here: 0 is the start of the line until a count is
// under way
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

// viKind is how an operator takes the text from the cursor to where a motion went
type viKind int

const (
	viExclusive viKind = iota
	viInclusive
	viLinewise
)

// viRange is the text an operator takes: from its first offset to its last, taken as its kind says
type viRange struct {
	from, to int
	kind     viKind
}

// span returns the offsets of the text the range holds, [a, b): whole lines run from the start of the first to the end of the last without
// its line break. An inclusive range takes a line break under its end only for a visual selection.
func (r viRange) span(t []rune, visual bool) (int, int) {
	if r.kind == viLinewise {
		return viLineStart(t, r.from), viLineEnd(t, r.to)
	}
	if r.kind == viInclusive && r.to < len(t) && (t[r.to] != '\n' || visual) {
		return r.from, r.to + 1
	}
	return r.from, r.to
}

// viDrawn is the selection the box drew: the text under it, where it starts and where the caret ends it
type viDrawn struct {
	ok        bool
	value     string
	near, far int
}

// viSought is a search: its text, whether it goes backward, and whether it matches whole words only
type viSought struct {
	text  []rune
	back  bool
	whole bool
}

// viChosen is the last visual selection, which gv selects again
type viChosen struct {
	ok         bool
	mode       viMode
	anchor, at int
}

// vi is the vi keys' state in a message box. Every command is a function over the text and the cursor, so the box applies what one
// returns through its own snapshots.
type vi struct {
	on   bool
	mode viMode
	cmd  viCmd
	// anchor is the end of a visual selection that stays while motions move the cursor, and at is the cursor in a visual mode, where the
	// box's caret shows the selection's far end instead
	anchor, at int
	drawn      viDrawn
	// want is the column j and k keep while wants is true, viToEnd for the end of every line. vertical is true for a key that moved up or
	// down, which keeps the column for the next one.
	want     int
	wants    bool
	vertical bool
	// find is the last f, F, t or T and found its character, which ; and , look for again
	find, found rune
	search      viSought
	// missed is a search that found nothing during the key under way
	missed string
	regs   map[rune]viReg
	typing viTyping
	last   viChange
	// stopped is where insert mode last ended, for gi, and inserted the text the last insert put in, for the . register
	stopped  int
	inserted string
	// rec is the register a macro records into, 0 while none records, and recorded holds the keys so far
	rec      rune
	recorded []viKey
	// played is the register @@ plays again
	played rune
	// queue holds the steps waiting to run, and waiting is true while the box reads the clipboard for a put before the queue goes on
	queue   []viQueued
	waiting bool
	chosen  viChosen
	// mark is the place in the box's undo trail of the text from before the insert or the replace under way while marked is true, so
	// leaving insert mode makes the whole insert one step
	mark   int
	marked bool
}

// visual reports whether a visual mode is on
func (v *vi) visual() bool { return v.mode == viVisual || v.mode == viVisualLine }

// pending reports whether a command is half typed
func (v *vi) pending() bool { return len(v.cmd.shown) > 0 || v.cmd.asking != 0 }

// pend returns what is half typed in normal or a visual mode, as the line above the input shows it
func (v *vi) pend() string { return string(v.cmd.shown) + string(v.cmd.query) }

// word returns the mode's name for the line above the input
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

// note keeps keys the box took itself in the macro being recorded
func (v *vi) note(ks ...viKey) {
	if v.rec != 0 {
		v.recorded = append(v.recorded, ks...)
	}
}

// press runs a key through the vi keys, then the steps it set going, a macro or the repeat key, until they end or wait for the box to
// undo, redo or paste. It returns the text, the cursor, and what the box does besides. A key pressed while the box still reads the
// clipboard for a put drops the steps that waited for it, so the key always goes in.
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

// run takes the steps waiting in the queue. A step a macro or the repeat key queued that fails drops the rest of what they queued.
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

// step takes one queued step in the mode that is on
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

// done ends the command and keeps the text and the cursor
func (v *vi) done(t []rune, at int) ([]rune, int, viDid, bool) {
	v.cmd = viCmd{}
	return t, at, viDid{}, true
}

// fail drops the command half typed and changes nothing
func (v *vi) fail(t []rune, at int) ([]rune, int, viDid, bool) {
	v.cmd = viCmd{}
	return t, at, viDid{}, false
}

// more keeps the command half typed for the next key
func (v *vi) more(t []rune, at int) ([]rune, int, viDid, bool) { return t, at, viDid{}, true }

// changed records the command just run as the change the repeat key plays again, and ends it
func (v *vi) changed() {
	n, counted := v.cmd.count()
	if !counted {
		n = 0
	}
	v.last = viChange{steps: slices.Clone(v.cmd.keys), n: n}
	v.cmd = viCmd{}
}

// command takes a key in normal or a visual mode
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

// normalKey takes the key that names a command in normal mode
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
	return v.motion(t, at, viMotions[k], 0)
}

// visualKey takes the key that names a command in a visual mode: a motion moves the cursor, the far end of the selection, and an operator
// works on the selection and returns to normal mode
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
		return v.motion(t, at, viMotions[k], 0)
	}
	return v.operate(t, at, sel, false)
}

// operand takes the key after an operator: the operator doubled for whole lines, a text object, or a motion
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
	return v.motion(t, at, viMotions[k], 0)
}

// waited takes the key that a command waited for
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

// gKey takes the key after g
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

// asked takes a key while a search is typed after / or ?: Enter runs it as a motion, Esc drops it, and backspace takes a character off it,
// or drops it when it is empty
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

// viMotions names the motion each key makes
var viMotions = map[viKey]string{
	'h': "h", 'l': "l", 'j': "j", 'k': "k", 'w': "w", 'W': "W", 'b': "b", 'B': "B", 'e': "e", 'E': "E", '0': "0", '^': "^", '$': "$",
	'|': "|", 'G': "G", '%': "%", '{': "{", '}': "}", 'n': "n", 'N': "N", '*': "*", '#': "#", ';': ";", ',': ",", ' ': " ", '+': "+",
	'-': "-", '_': "_", viBack: "bs", viLeft: "h", viRight: "l", viUp: "k", viDown: "j", viHome: "0", viEnd: "$",
}

// viOne marks the motions whose deletes always go to register 1, as in vim
var viOne = map[string]bool{"%": true, "{": true, "}": true, "n": true, "N": true, "*": true, "#": true, "g*": true, "g#": true}

// motion moves by the named motion: an operator takes the text from the cursor to where it went, a visual mode moves the selection's far
// end, and normal mode moves the cursor there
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
		return v.operate(t, at, r, viOne[name])
	}
	v.cmd = viCmd{}
	if v.visual() {
		return t, min(to, len(t)), viDid{}, true
	}
	return t, viHeld(t, to), viDid{}, true
}

// move returns where the named motion goes from at with the count n, and how an operator takes the text up to there. It reports false for
// a motion that cannot go.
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

// seek moves to the nth match of the search text, and keeps the text it missed when nothing matches
func (v *vi) seek(t []rune, at int, q []rune, back, whole bool, n int) (int, viKind, bool) {
	to, ok := viSeek(t, at, q, back, whole, n)
	if !ok {
		v.missed = string(q)
	}
	return to, viExclusive, ok
}

// operate applies the operator waiting in the command to the range, and ends the command. special marks a motion whose deletes always go
// to register 1.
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
		// A delete over lines that leaves only blanks after it, from the line's indent, takes the whole lines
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

// whole applies the operator to n whole lines from the cursor's line, as a doubled operator does
func (v *vi) whole(t []rune, at, n int) ([]rune, int, viDid, bool) {
	line, lines := viLine(t, at), viLines(t)
	if n > 1 && line == lines-1 {
		return v.fail(t, at)
	}
	return v.operate(t, at, viRange{from: at, to: viLineAt(t, min(line+n-1, lines-1)), kind: viLinewise}, false)
}

// changeWord is cw and cW: on a word they change to its end, as ce does, and on blanks they change up to the next word, as dw does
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

// insert enters insert mode at the place the command names: i at the cursor, a after it, I before the line's first non-blank, gI at its
// start, A at its end, o and O on a new line below or above, gi where insert mode last ended. The count types the insert that many times.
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

// begin starts an insert that a command began, from the text and the cursor it left
func (v *vi) begin(t []rune, at int, steps []viQueued, n, times int, open rune, visual bool) {
	v.typing = viTyping{ok: true, text: slices.Clone(t), at: at, n: n, times: max(times, 1), open: open, keys: slices.Clone(steps),
		visual: visual}
	v.cmd = viCmd{}
	v.mode = viInsert
}

// typed begins an insert for the repeat key at the text and the cursor from before the first change typed in insert mode, the way i
// begins one, when no command began one
func (v *vi) typed(t []rune, at int) {
	if v.mode == viInsert && !v.typing.ok {
		v.typing = viTyping{ok: true, text: slices.Clone(t), at: at, times: 1, keys: []viQueued{{k: 'i'}}}
	}
}

// insertKey takes a key in insert mode, where the vi keys see one only from a macro, the repeat key or the tests: the box types the
// user's own keys itself
func (v *vi) insertKey(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	switch k {
	case viEsc:
		return v.stop(t, at)
	case viEnter:
		return t, at, viDid{do: viDoSend}, true
	case viRedo:
		return t, at, viDid{do: viDoRedo, n: 1}, true
	case viUp, viDown, viLeft, viRight, viHome, viEnd:
		// A move ends the insert under way, and the next text typed begins another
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

// stop leaves insert mode for normal mode. The text the insert typed goes in again for its count, the repeat key and the . register learn
// the insert, and the cursor steps back onto the last character typed unless it is at the start of its line.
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

// viInserted compares the text from when an insert began at the offset at with the text now: how many characters before and after at
// the insert took out, and what it put in their place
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

// replace enters replace mode, where each typed character takes the place of the one under the cursor. The count types the same keys
// over the text that many times.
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

// replaceKey takes a key in replace mode: a typed character goes over the one under the cursor, backspace steps back and puts back what
// was there, and Esc returns to normal mode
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
		// A move starts the replace over from the new place
		v.typing = viTyping{ok: true, times: 1, keys: []viQueued{{k: 'R'}}}
		return t, viStep(t, at, k), viDid{}, true
	}
	t, at = v.over(t, at, k)
	return t, at, viDid{}, true
}

// over types one character in replace mode: over the character under the cursor, or added at the end of the line, as a line break always
// is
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

// replaceChars is r: n characters from the cursor become the typed one, or one line break for Enter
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

// replaceSelection is r in a visual mode: every character of the selection but a line break becomes the typed one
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

// tilde is ~: it changes the case of n characters from the cursor and moves past them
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

// joinLines is J and gJ: it joins n lines from the cursor's, two at least
func (v *vi) joinLines(t []rune, at, n int, spaces bool) ([]rune, int, viDid, bool) {
	out, to, ok := viJoin(t, at, n, spaces)
	if !ok {
		return v.fail(t, at)
	}
	v.changed()
	return out, to, viDid{}, true
}

// joinSelection is J and gJ in a visual mode: it joins the selected lines, two at least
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

// viJoin joins n lines from the line holding at, two at least and as many as there are. With spaces one space joins two lines, none when
// the first ends with a blank, the second is empty or starts with a closing bracket, and the second loses its indent; without spaces the
// lines join as they are. The cursor goes where the last two lines joined.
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

// put is p and P: a register's text after the cursor or before it, count times, and whole lines below or above the cursor's line. after
// leaves the cursor just past the text, as gp and gP do. The clipboard registers are the box's own paste.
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
			// Below the last line, which has no line break of its own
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

// putOver is p and P in a visual mode: a register's text takes the place of the selection. p keeps what the selection held in the unnamed
// register, and P leaves the registers as they are.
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

// repeat is the repeat key: it plays the last change again, with a new count in place of its own. A put from a numbered register goes on
// to the next register, so u and the repeat key walk the older deletes.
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

// play is @ and a register's name, or @@ for the register played last: it plays the register's text as keys n times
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

// stopRecording ends the macro being recorded and keeps its keys, without the q that ended it, in its register: an upper case name adds
// them to the lower case register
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

// viRegister reports whether a double quote can name the register
func viRegister(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(`"-_+*./`, r)
}

// viRecordable reports whether q can record a macro into the register
func viRecordable(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '"'
}

// read returns what a register holds, and false for an empty register and for the clipboard registers, which the box reads itself. The .
// register holds the text the last insert put in and the / register the last search.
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

// store keeps a yank or a delete in a register, and returns the copy the box makes for the clipboard registers. An upper case name adds to
// the lower case register. With no register named a yank goes to register 0, and a delete to register 1, the older ones moving up, when it
// holds a line break or special says its motion always does, and to the small delete register when it stays within a line. The unnamed
// register holds the text every time but for the black hole register. It reports false for a register that cannot be written.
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

// viLined returns text that ends with a line break, as whole lines do in a register
func viLined(text string) string {
	if text == "" || strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

// object takes a text object after i or a: an operator takes the text it covers, and a visual mode selects it, or grows a selection that
// already covers it to the next one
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

// viLast returns the last offset a range covers
func viLast(r viRange) int {
	if r.kind == viExclusive && r.to > r.from {
		return r.to - 1
	}
	return r.to
}

// viObject returns the range of a text object: a word or a WORD, a paragraph, a quoted string, or a bracket pair with what it holds. around
// takes the white space or the quotes and brackets with it.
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

// choose enters a visual mode from normal mode, with the anchor at the cursor
func (v *vi) choose(t []rune, at int, k viKey) ([]rune, int, viDid, bool) {
	v.mode, v.anchor = viVisual, at
	if k == 'V' {
		v.mode = viVisualLine
	}
	return v.done(t, at)
}

// reselect is gv: it selects the last visual selection again
func (v *vi) reselect(t []rune, at int) ([]rune, int, viDid, bool) {
	if !v.chosen.ok {
		return v.fail(t, at)
	}
	v.mode, v.anchor = v.chosen.mode, min(v.chosen.anchor, len(t))
	return v.done(t, min(v.chosen.at, len(t)))
}

// unselect leaves a visual mode for normal mode, and keeps the selection for gv
func (v *vi) unselect(t []rune, at int) ([]rune, int, viDid, bool) {
	v.leaveSelection(at)
	return v.done(t, viHeld(t, at))
}

// leaveSelection keeps the visual selection for gv and returns to normal mode
func (v *vi) leaveSelection(at int) {
	if v.visual() {
		v.chosen = viChosen{ok: true, mode: v.mode, anchor: v.anchor, at: at}
	}
	v.mode = viNormal
	v.cmd = viCmd{}
}

// selection returns the visual selection: characters from the anchor to the cursor, both taken, or the lines they are on
func (v *vi) selection(t []rune, at int) viRange {
	r := viRange{from: min(v.anchor, at), to: max(v.anchor, at), kind: viInclusive}
	if v.mode == viVisualLine {
		r.kind = viLinewise
	}
	r.from, r.to = min(r.from, len(t)), min(r.to, len(t))
	return r
}

// ends returns where the box's selection starts and where its caret ends it for the visual selection: from the anchor to past the cursor's
// character, or from past the anchor's character back to the cursor when the cursor is before the anchor, and whole lines in visual line
// mode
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

// visualSteps returns the steps that repeat the command typed on the visual selection: the keys that select as much text from the cursor,
// the count, then the command's keys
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

// viDigits returns the keys that type the count n
func viDigits(n int) []viQueued {
	var out []viQueued
	for _, d := range strconv.Itoa(n) {
		out = append(out, viQueued{k: viKey(d)})
	}
	return out
}

// viSplice returns a new text with [a, b) taken out and put in its place
func viSplice(t []rune, a, b int, put []rune) []rune {
	out := make([]rune, 0, len(t)-(b-a)+len(put))
	out = append(out, t[:a]...)
	out = append(out, put...)
	return append(out, t[b:]...)
}

// viCut returns the span that deleting whole lines takes out: the lines with the line break after them, or before them for the last line
func viCut(t []rune, a, b int) (int, int) {
	switch {
	case b < len(t):
		return a, b + 1
	case a > 0:
		return a - 1, b
	}
	return a, b
}

// viCase returns r in the case the operator asks for: g~ swaps it, gu lowers it and gU raises it
func viCase(op string, r rune) rune {
	switch {
	case op == "gu":
		return unicode.ToLower(r)
	case op == "gU", unicode.IsLower(r):
		return unicode.ToUpper(r)
	}
	return unicode.ToLower(r)
}

// viBlank reports whether r is a blank within a line
func viBlank(r rune) bool { return r == ' ' || r == '\t' }

// viLineStart returns the offset where the line holding at starts
func viLineStart(t []rune, at int) int {
	for at > 0 && t[at-1] != '\n' {
		at--
	}
	return at
}

// viLineEnd returns the offset of the line break that ends the line holding at, or the text's length on the last line
func viLineEnd(t []rune, at int) int {
	for at < len(t) && t[at] != '\n' {
		at++
	}
	return at
}

// viLineLast returns the offset of the last character on the line holding at, or the line's start for an empty line
func viLineLast(t []rune, at int) int { return max(viLineStart(t, at), viLineEnd(t, at)-1) }

// viHeld returns at moved onto a character of its line, where the cursor rests in normal mode
func viHeld(t []rune, at int) int {
	at = min(max(at, 0), len(t))
	return min(at, viLineLast(t, at))
}

// viLine returns the number of the line holding at, counted from zero
func viLine(t []rune, at int) int {
	n := 0
	for _, r := range t[:min(at, len(t))] {
		if r == '\n' {
			n++
		}
	}
	return n
}

// viLines returns the number of lines in the text
func viLines(t []rune) int { return viLine(t, len(t)) + 1 }

// viLineAt returns the offset where line n starts, or the last line's start for an n past it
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

// viEmpty reports whether at is the start of an empty line
func viEmpty(t []rune, at int) bool {
	return at == viLineStart(t, at) && (at == len(t) || t[at] == '\n')
}

// viFirst returns the first non-blank of the line holding at, or its last character when the line holds only blanks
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

// viInIndent reports whether only blanks come before at on its line, the character at at too when extra is 1
func viInIndent(t []rune, at, extra int) bool {
	s, e := viLineStart(t, at), viLineEnd(t, at)
	i := s
	for i < e && viBlank(t[i]) {
		i++
	}
	return i-s >= at-s+extra
}

// viAdjust follows vim for an exclusive range that ends at the start of a later line: it ends at the end of the line before, and takes
// whole lines when it starts in the indent
func viAdjust(t []rune, r viRange) viRange {
	if r.kind != viExclusive || r.to <= r.from || r.to != viLineStart(t, r.to) || viLine(t, r.from) == viLine(t, r.to) {
		return r
	}
	if viInIndent(t, r.from, 0) {
		return viRange{from: r.from, to: r.to - 1, kind: viLinewise}
	}
	return viRange{from: r.from, to: r.to - 1, kind: viExclusive}
}

// viClass returns the class of the character at at for word motions: 0 for a blank, a line break or the text's end, 1 for punctuation,
// 2 for a word character, and a class of its own for a script that makes words of its own and for symbols. A WORD motion puts every
// non-blank in class 1.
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

// viInc steps at one character forward the way vim steps its cursor: onto the end of the line after its last character, and from there to
// the next line. It reports 0 for a step within the line, 2 for a step onto the line's end, 1 for a step to the next line, and -1 at the
// text's end, where at stays.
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

// viDec steps at one character back: from a line's start onto the end of the line above. It reports 0 within the line, 1 for a step to
// the line above, and -1 at the text's start.
func viDec(t []rune, at int) (int, int) {
	switch {
	case at <= 0:
		return 0, -1
	case t[at-1] == '\n':
		return at - 1, 1
	}
	return at - 1, 0
}

// viIncl steps forward as viInc does, over the end of a line that is not empty
func viIncl(t []rune, at int) (int, int) {
	at, r := viInc(t, at)
	if r >= 1 && at > viLineStart(t, at) {
		at, r = viInc(t, at)
	}
	return at, r
}

// viDecl steps back as viDec does, onto the last character of a line above that is not empty
func viDecl(t []rune, at int) (int, int) {
	at, r := viDec(t, at)
	if r == 1 && at > viLineStart(t, at) {
		at, r = viDec(t, at)
	}
	return at, r
}

// viWordForward moves at over n words the way vim's w and W do. stop is true while an operator waits, and then the last word ends at the
// end of its line rather than at the next line.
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

// viWordEnd moves at to the end of the nth word the way vim's e and E do. stop keeps a cursor already at the end of a word there for the
// first word, which cw needs, and empty stops at an empty line.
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

// viSkip moves at forward past the characters of the class, and reports -1 when it reaches the text's end on the way
func viSkip(t []rune, at, class int, big bool) (int, int) {
	r := 0
	for viClass(t, at, big) == class {
		if at, r = viInc(t, at); r == -1 {
			return at, -1
		}
	}
	return at, r
}

// viWordBack moves at back over n words the way vim's b and B do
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

// viWordEndBack moves at back to the end of the nth word before it the way vim's ge and gE do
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

// viStep moves the cursor the way an arrow, Home or End key does while typing: within the line, or to the same column of the line above
// or below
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

// viFindChar finds the nth c on the line the way f, F, t and T do. again is true for ; and , which step past a match right beside the
// cursor for t and T.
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

// viPartner returns the bracket that pairs with the round, square or curly bracket at at, over the pairs nested between them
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

// viParagraph moves over n paragraphs the way vim's } and { do: to the next empty line, or at the text's end onto its last character,
// which the motion then takes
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

// viWordAt returns the word under or after the cursor on its line for * and #, where it starts, and whether it is made of word characters,
// which match only whole words. Without a word it takes the run of other characters under or after the cursor.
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

// viSeek returns the nth match of q from at, forward or backward and going on around the text's ends; whole keeps to matches that stand
// alone as words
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

// viMatch reports whether q is written at i, as a whole word when whole asks for one
func viMatch(t []rune, i int, q []rune, whole bool) bool {
	end := i + len(q)
	if end > len(t) || !slices.Equal(t[i:end], q) {
		return false
	}
	return !whole || (i == 0 || viClass(t, i-1, false) < 2) && (end == len(t) || viClass(t, end, false) < 2)
}

// viWordObject is iw, aw, iW and aW the way vim makes them: the word or the blanks under the cursor, and with around the blanks after it,
// or before it when none follow, each count taking one more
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
		// Without blanks after the word the blanks before it go with it, but not a line's indent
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

// viParagraphObject is ip and ap the way vim makes them: the lines of the paragraph or of the blank lines under the cursor, and with around
// the blank lines after it, or before it when none follow, each count taking one more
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

// viQuoteObject is i" and a" and the other quotes the way vim makes them, within the cursor's line: the quoted text under the cursor, or
// the first after it. around takes the quotes and the blanks after them, or before them when none follow, and a count of 2 takes the quotes
// alone.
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

// viBlockObject is i( and a( and the other bracket pairs the way vim makes them: the nth pair around the cursor, a bracket under the
// cursor counting as inside its pair, with or without its brackets. Without them a closing bracket alone on its line after an indent stays
// out with its indent, and so does the line break after an opening bracket.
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

// viUnclosed returns the nearest open bracket before at that no close bracket between pairs with, or forward the nearest close bracket
// after at that no open bracket between pairs with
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

// viActions maps the actions that carry a named vi key to the key
var viActions = map[string]viKey{
	"vi.escape": viEsc, "vi.redo": viRedo, "composer.send": viEnter, "text.delete.back": viBack, "text.delete.forward": viDelete,
	"text.newline": viNewline, "text.left": viLeft, "text.right": viRight, "composer.up": viUp, "composer.down": viDown,
	"text.line.start": viHome, "text.line.end": viEnd,
}

// viKey takes a key typed outside insert mode while vi keys are on, where every character is a command
func (c *Composer) viKey(msg tea.KeyPressMsg) tea.Cmd {
	var cmds []tea.Cmd
	for _, k := range viKeys(msg.Text) {
		cmds = append(cmds, c.viPress(k))
	}
	return tea.Batch(cmds...)
}

// viAction gives the named keys their vi meaning outside insert mode, and Esc and redo theirs in insert mode, where the other named keys
// keep their meaning and a macro being recorded keeps them. It reports false for an action that does what it does without vi keys: any
// other action drops what was half typed and works on the box as it is, a visual selection being the box's own, and viHold then takes the
// box's selection or its loss as the visual mode's.
func (c *Composer) viAction(id string) (tea.Cmd, bool) {
	v := &c.vi
	if !v.on || c.stash.Opened() || c.Completing() {
		return nil, false
	}
	k, named := viActions[id]
	moves := k >= viUp && k <= viEnd && k != viDelete
	if v.mode == viInsert {
		switch {
		case k == viEsc || k == viRedo:
			return c.viPress(k), true
		case named:
			v.note(k)
		}
		if moves {
			// A move ends the insert under way: its edits become one undo step, and the next text typed begins another insert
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

// viPress runs a key through the vi keys and applies what they did
func (c *Composer) viPress(k viKey) tea.Cmd {
	return c.viApply(func(t []rune, at int) ([]rune, int, viDid) { return c.vi.press(t, at, k) })
}

// viApply applies what the vi keys did: the text and the cursor through c.restore and c.tracked, so the box's undo trail, its draft and
// its completion follow them, then the clipboard, a notice, a send, the box's own undo and redo, a paste, and the selection of a visual
// mode. The steps queued behind an undo or a redo run once it is done.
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

// viFollow does what the vi keys asked of the box besides taking the text: a copy to the system clipboard, a notice for a search that
// found nothing, a send, the box's own undo or redo, or its paste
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

// viPasted follows a put from the clipboard: the cursor goes onto the last character it brought, or onto its first for more than a line,
// and the steps that waited for it run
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

// viCursor returns the cursor the vi keys work from: the box's caret, or in a visual mode the cursor the keys left, since the caret ends
// the selection there. A selection that changed outside the vi keys ends the visual mode at the caret.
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

// viDraw shows the visual selection as the text area's own: the selection cleared and the caret put at its near end, then one press of a
// selection key for each character to its far end, the text area's keys set for that moment to the two selection keys. A selection that
// only moved its far end grows or shrinks from where it is. It clears the selection once no visual mode is on.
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

// viSelected takes a selection the text area holds outside insert mode, made with the pointer or a selection key, as visual mode from
// where it began to where the caret ended it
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

// viOffset returns the rune offset of a place in the text area's text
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

// viPointed follows a press on the text while vi keys are on: in insert mode the insert under way ends there, in replace mode the replace
// starts over there, and otherwise a drag selects in visual mode and a click puts the cursor on a character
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

// viHold keeps the vi state true to the box after the box did something itself: a selection the text area holds outside insert mode
// becomes visual mode, a visual selection that changed ends the visual mode, and in normal mode the caret rests on a character, never past
// the last one of a line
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

// viSettle makes the edits of the insert or the replace that just ended one step of the undo trail
func (c *Composer) viSettle() {
	if v := &c.vi; v.marked {
		if keep := max(v.mark, 0) + 1; keep < len(c.undo) {
			clear(c.undo[keep:])
			c.undo = c.undo[:keep]
		}
	}
	c.vi.marked = false
}

// viSwitch turns vi keys on or off. Turning them off returns the box to insert mode, drops what was half typed and ends a macro being
// recorded.
func (c *Composer) viSwitch(on bool) {
	v := &c.vi
	if v.on == on {
		return
	}
	c.viBack()
	v.on, v.rec, v.recorded, v.queue, v.waiting = on, 0, nil, nil, false
}

// viBack returns the box to insert mode with nothing half typed, as a send does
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

// viNote returns the start of the line above the input while vi keys are on: the mode, the register a macro records into, and what is
// half typed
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

// viCaret returns where the caret shows while a search is typed: after the search text on the line above the input, wrapped as the line
// wraps
func (c *Composer) viCaret() (int, int) {
	lead, room := space.Lead, paneLine(c.width)-space.Lead
	if room < 1 {
		lead, room = 0, paneLine(c.width)
	}
	rows := strings.Split(render.Wrap(c.viNote(), room), "\n")
	return min(lead+ansi.StringWidth(rows[len(rows)-1]), max(paneLine(c.width)-1, 0)), min(len(rows)-1, c.top-1)
}

// viShape returns the caret's shape for the mode: a block in normal mode, an underline in replace mode, a bar in a visual mode, and the
// box's own in insert mode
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
