package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
)

// Lines of a tool's result shown before the rest folds away
const preview = 12

// Kinds of the parts of a transcript, each drawn on its own
const (
	partEntry = iota
	partAside
	partRun
)

// One part of the transcript as the window draws it: an entry, an aside or a line the user ran, by its place among those of its kind
type part struct {
	kind, index int
}

// Where the order of the parts stands just past its last entry: the parts, entries, asides and lines run before that point. What comes
// after it is all that a new entry or aside can move
type orderMark struct {
	parts, entries, asides, runs int
}

// What every part is drawn for, a change of any of which draws them all again: the width, the look, how reasoning and calls fold, and the
// tools and settings the views read as they were read
type paintKey struct {
	width    int
	look     theme.ID
	thinking string
	expanded bool
	tools    int
	shown    int
	// Times beside messages, room between parts and tool lines, as Session display sets them (display.go)
	display displayLook
}

// Rows of a part as drawn, and for a line run the change of the line they show
type drawing struct {
	rows    []row
	drawn   bool
	version int
}

// What the window drew of its transcript, so a frame draws again only what changed: the rows of each part, the parts in order and the rows
// of them all in a row, the live tail after them
type painting struct {
	key   paintKey
	parts []part
	mark  orderMark
	// Place in parts of each entry, aside and line run, -1 for one not placed
	entryAt, asideAt, runAt []int
	entries, asides         []drawing
	runs                    map[*lineRun]drawing
	// First row of each part among the rows, where the blank row apart from the part before goes
	starts []int
	// Rows of the settled parts, then those of the live tail. The first row of each turn the user started among them, which the scrollbar
	// ticks, and a count that moves each time the rows are laid out again
	rows    []row
	settled int
	turns   []int
	laid    int
	// Part each fold is drawn in, so toggling it draws that part alone again, and whether each fold was drawn open
	owner map[string]part
	opens map[string]bool
	// Parts drawn again for what the window changed in them, whether every part is drawn again, and whether the lines run moved among them
	stale     map[part]bool
	all       bool
	runsMoved bool
	// Key that stops a line still running, as the lines name it
	stop string
	// Whether the painting started over and is not laid out whole yet, and since when. What the window shows of the transcript, which stays
	// what it showed before the painting started over until it is laid out whole. And whether the markdown that messages took away goes
	// once it is
	fresh   bool
	began   time.Time
	view    laidOut
	collect bool
	// Parts that drew rows standing in for a picture still being laid out, which are drawn again once pictures came ready, and the count
	// of the pictures that had come ready when the parts were last looked over
	pending map[part]bool
	ready   uint64
}

// Most time one drawing of the window spends laying out parts, the frames after it going on from where it stopped, so a long transcript drawn
// whole, as when a long session opens, the width or the look changes or every call folds, or many parts that came while the window was out of
// view, never holds the UI loop
const layoutBudget = 8 * time.Millisecond

// Rows of the transcript as the window shows them: the rows, how many of them come before the live tail, and the first row of each turn the
// person started among them
type laidOut struct {
	rows    []row
	settled int
	turns   []int
}

// Markdown of a text as drawn, and the drawing of the whole transcript that last read it
type markdownLines struct {
	lines []string
	used  int
}

// markdownAt has the texts' markdown as drawn for one pane width and look.
type markdownAt struct {
	width int
	look  theme.ID
	lines map[markdownOf]*markdownLines
}

// markdownOf is a text's markdown key: the text, and its wrap width, which is narrower for a nested text.
type markdownOf struct {
	text  string
	width int
}

// Takes the markdown drawn at the width and look of the key, kept from when they were last in use, in place of that of the width and look
// before, which is kept in its turn: a window that opens beside the window and closes again has none of the transcript's markdown drawn again
func (c *chat) rewrap(key paintKey) {
	was := markdownAt{width: c.painted.key.width, look: c.painted.key.look, lines: c.rendered}
	c.rendered = nil
	if kept := c.drawnBefore; kept.lines != nil && kept.width == key.width && kept.look == key.look {
		c.rendered = kept.lines
	}
	c.drawnBefore = markdownAt{}
	if was.lines != nil {
		c.drawnBefore = was
	}
}

// Whether parts of the transcript are still to be laid out, over the frames to come
func (c *chat) laying() bool { return len(c.painted.starts) < len(c.painted.parts) }

// paint returns the transcript's rows at the width: the parts drawn before unchanged, the parts with changed rows drawn again and laid out
// from the first changed part on, then the live tail of the streaming reply. It lays the parts out a share of a frame at a time. A painting
// that started over shows the window's earlier rows until then, or the opening line when there were none, and a painting that grew shows
// the parts laid out so far.
func (c *chat) paint(w int) []row {
	p, t := &c.painted, &c.log
	look := c.kit.Env.Theme
	key := paintKey{width: w, look: look.ID(), thinking: c.thinking, expanded: c.expanded, tools: c.toolsRead, shown: c.desk.shownRead,
		display: c.displayed()}
	if key != p.key || p.all || t.moved {
		collect := p.collect
		if key.width != p.key.width || key.look != p.key.look {
			c.rewrap(key)
		}
		if t.cut {
			// Messages went for good or came to say something else, whose markdown goes once every part kept read its own again, and that
			// kept for another width or look at once
			collect = true
			c.markGen++
			c.drawnBefore = markdownAt{}
		}
		// The count of layouts goes on, so the scrollbar drawn for a layout before is never taken for one of this painting
		*p = painting{key: key, runsMoved: true, laid: p.laid, fresh: true, began: time.Now(), view: p.view, collect: collect}
		t.moved, t.cut = false, false
	}
	if p.runs == nil {
		p.runs, p.owner, p.opens, p.stale = map[*lineRun]drawing{}, map[string]part{}, map[string]bool{}, map[part]bool{}
		p.pending = map[part]bool{}
	}
	from := len(p.parts)
	switch {
	case p.runsMoved:
		clear(p.runs)
		from = c.order(orderMark{})
	case t.added:
		from = c.order(p.mark)
	}
	p.runsMoved, t.added = false, false
	for i := range t.changed {
		if i < len(p.entries) {
			p.entries[i] = drawing{}
		}
		if i < len(p.entryAt) && p.entryAt[i] >= 0 {
			from = min(from, p.entryAt[i])
		}
	}
	clear(t.changed)
	for stale := range p.stale {
		from = min(from, c.unpaint(stale))
	}
	clear(p.stale)
	// Pictures that were being laid out came ready: the parts that drew rows standing in for one are drawn again with it
	if ready := c.kit.Env.Graphics.Laid(); ready != p.ready {
		p.ready = ready
		for waited := range p.pending {
			from = min(from, c.unpaint(waited))
		}
		clear(p.pending)
	}
	stop := ""
	if len(c.runs) > 0 {
		stop = c.kit.WM.Keys().Display("session.stop")
	}
	if stop != p.stop {
		p.stop = stop
		clear(p.runs)
	}
	for i, run := range c.runs {
		if drawn, ok := p.runs[run]; (!ok || drawn.version != run.version) && i < len(p.runAt) && p.runAt[i] >= 0 {
			from = min(from, p.runAt[i])
		}
	}
	if from < len(p.parts) || len(p.starts) != len(p.parts) {
		c.layout(from, w)
	}
	if len(p.starts) < len(p.parts) {
		// A painting that started over shows what the window showed before until it is laid out whole, or that the session opens when that was
		// nothing. One that only grew shows the parts laid out so far, those after them coming over the frames to come
		switch {
		case !p.fresh:
			p.view = laidOut{rows: p.rows, settled: p.settled, turns: p.turns}
		case p.view.settled == 0:
			var opening []row
			for _, text := range spinning(openingWords, p.began, w, look) {
				opening = append(opening, row{text: text})
			}
			return opening
		}
		return p.view.rows
	}
	p.fresh = false
	if p.collect {
		p.collect = false
		for of, kept := range c.rendered {
			if kept.used != c.markGen {
				delete(c.rendered, of)
			}
		}
	}
	c.tail(w)
	p.view = laidOut{rows: p.rows, settled: p.settled, turns: p.turns}
	return p.rows
}

// Forgets the rows of a part, answering its place among the parts, past them all for one not placed
func (c *chat) unpaint(pt part) int {
	p := &c.painted
	places := p.entryAt
	switch pt.kind {
	case partEntry:
		if pt.index < len(p.entries) {
			p.entries[pt.index] = drawing{}
		}
	case partAside:
		places = p.asideAt
		if pt.index < len(p.asides) {
			p.asides[pt.index] = drawing{}
		}
	case partRun:
		places = p.runAt
		if pt.index < len(c.runs) {
			delete(p.runs, c.runs[pt.index])
		}
	}
	if pt.index < len(places) && places[pt.index] >= 0 {
		return places[pt.index]
	}
	return len(p.parts)
}

// Draws the part of the fold again, the fold having been toggled
func (c *chat) restyle(id string) {
	if owner, ok := c.painted.owner[id]; ok {
		c.painted.stale[owner] = true
	}
}

// Lays out the order of the parts from the mark on, all of it from a zero mark: the asides noted before each entry and the lines the user
// ran before it come ahead of it, those after the last entry after it. Answers the first place whose part is not the one there before
func (c *chat) order(mark orderMark) int {
	p, t := &c.painted, &c.log
	if mark.parts == 0 {
		p.entryAt, p.asideAt, p.runAt = p.entryAt[:0], p.asideAt[:0], p.runAt[:0]
	}
	var suffix []part
	place := func(pt part) {
		at := mark.parts + len(suffix)
		switch pt.kind {
		case partEntry:
			p.entryAt = placed(p.entryAt, pt.index, at)
		case partAside:
			p.asideAt = placed(p.asideAt, pt.index, at)
		case partRun:
			p.runAt = placed(p.runAt, pt.index, at)
		}
		suffix = append(suffix, pt)
	}
	next := mark
	e, n, r := mark.entries, mark.asides, mark.runs
	for ; e < len(t.entries); e++ {
		for n < len(t.asides) && t.asides[n].after <= e {
			place(part{kind: partAside, index: n})
			n++
		}
		if at := t.entries[e].message.GetTime(); at != nil {
			before := at.AsTime()
			for r < len(c.runs) && (before.IsZero() || c.runs[r].ran.Time.Before(before)) {
				place(part{kind: partRun, index: r})
				r++
			}
		}
		place(part{kind: partEntry, index: e})
		next = orderMark{parts: mark.parts + len(suffix), entries: e + 1, asides: n, runs: r}
	}
	for ; r < len(c.runs); r++ {
		place(part{kind: partRun, index: r})
	}
	for ; n < len(t.asides); n++ {
		place(part{kind: partAside, index: n})
	}
	old := p.parts[min(mark.parts, len(p.parts)):]
	same := 0
	for same < len(suffix) && same < len(old) && suffix[same] == old[same] {
		same++
	}
	p.parts, p.mark = append(p.parts[:mark.parts], suffix...), next
	return mark.parts + same
}

// The places with the one of the index set, those before it that were never placed at none
func placed(places []int, index, at int) []int {
	for len(places) <= index {
		places = append(places, -1)
	}
	places[index] = at
	return places
}

// layout lays the rows out again from the part at the place given, each part drawn again only when its rows were not kept, and each part
// space.Gap rows apart from the part before it at every density but the dense one, and at every density where a box's edge meets the
// part before. It stops once it spent its share of the frame, and the next drawing continues from there.
func (c *chat) layout(from, w int) {
	p := &c.painted
	from = min(from, len(p.starts), len(p.parts))
	start := p.settled
	if from < len(p.starts) {
		start = p.starts[from]
	}
	rows, starts, turns := p.rows[:start], p.starts[:from], p.turns
	for len(turns) > 0 && turns[len(turns)-1] >= start {
		turns = turns[:len(turns)-1]
	}
	began := time.Now()
	for i, pt := range p.parts[from:] {
		if i > 0 && time.Since(began) > layoutBudget {
			break
		}
		starts = append(starts, len(rows))
		if drawn := c.draw(pt, w); len(drawn) > 0 {
			if len(rows) > 0 && (c.spaced() || rows[len(rows)-1].edge || drawn[0].edge) {
				rows = append(rows, make([]row, space.Gap)...)
			}
			if c.turn(pt) {
				turns = append(turns, len(rows))
			}
			rows = append(rows, drawn...)
		}
	}
	p.rows, p.starts, p.turns, p.settled, p.laid = rows, starts, turns, len(rows), p.laid+1
}

// Whether the part starts a turn: a message the user sent that the transcript shows
func (c *chat) turn(pt part) bool {
	if pt.kind != partEntry {
		return false
	}
	message := c.log.entries[pt.index].message
	return message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden"
}

// draw returns a part's rows, the kept rows when the part was drawn already.
func (c *chat) draw(pt part, w int) []row {
	p, t := &c.painted, &c.log
	d := &drawer{c: c, w: w, look: c.kit.Env.Theme, part: &pt}
	switch pt.kind {
	case partAside:
		for len(p.asides) <= pt.index {
			p.asides = append(p.asides, drawing{})
		}
		if kept := p.asides[pt.index]; kept.drawn {
			return kept.rows
		}
		d.prose(c.markup(t.asides[pt.index].text, d.body()))
		p.asides[pt.index] = drawing{rows: d.rows, drawn: true}
	case partRun:
		run := c.runs[pt.index]
		if kept, ok := p.runs[run]; ok && kept.version == run.version {
			return kept.rows
		}
		if run.liner.Shown != nil {
			d.gap()
			d.presented(run.id, run.liner.Shown(run.ran, d.inner(), d.look, p.stop))
		}
		p.runs[run] = drawing{rows: d.rows, drawn: true, version: run.version}
	default:
		for len(p.entries) <= pt.index {
			p.entries = append(p.entries, drawing{})
		}
		if kept := p.entries[pt.index]; kept.drawn {
			return kept.rows
		}
		d.entry(pt.index)
		d.stamp(pt.index)
		d.summary(pt.index)
		p.entries[pt.index] = drawing{rows: d.rows, drawn: true}
	}
	return d.rows
}

// tail lays out the live tail after the settled rows: the streaming reasoning and reply, the running subagents, the working line, and each
// wait the window started itself beside its spinner. The streaming reply, the subagents, the working line and each wait are separate parts,
// so each gets the gap between parts above it, and the reply gets the gap between blocks under its reasoning.
func (c *chat) tail(w int) {
	p, t := &c.painted, &c.log
	look := c.kit.Env.Theme
	d := &drawer{c: c, w: w, look: look, rows: p.rows[:p.settled], opening: true}
	c.dueAt = time.Time{}
	if t.reasoning.Len() > 0 {
		d.thinking("live:thinking", func() []string { return c.paced(&c.liveThought, &c.thought, t.reasoning.String(), d.body(), look) })
	}
	if t.text.Len() > 0 {
		d.prose(c.paced(&c.liveReply, &c.streaming, t.text.String(), d.body(), look))
	}
	// The subagents and the activity show unless their parts are hidden (display.go)
	if c.fold(agentconfig.PartSubagents) != toggle.FoldHidden {
		if spawned := c.spawnRows(w); len(spawned) > 0 {
			d.opening = true
			d.gap()
			d.rows = append(d.rows, spawned...)
		}
	}
	working := c.fold(agentconfig.PartActivity) != toggle.FoldHidden
	if working && t.busy && t.text.Len() == 0 && t.reasoning.Len() == 0 && len(t.approvals) == 0 && t.questions == nil {
		d.opening = true
		d.gap()
		d.text("", "Working...", d.dim)
	}
	for _, e := range c.errands {
		d.opening = true
		d.gap()
		d.adds(spinning(e.text, e.since, w, look))
	}
	p.rows = d.rows
}

// spinning lays out what the window waits on at space.Lead, the turning spinner in the mark column, the mark column left blank in a look
// that has no spinner.
func spinning(text string, since time.Time, w int, look theme.Theme) []string {
	mark := ""
	if spinner := render.Spinner(cards.SpinFrame(since), look); spinner != "" {
		mark = render.Cool(spinner, look)
	}
	return atLead(mark, text, w, func(part string) string { return render.Dim(part, look) })
}

// A stream drawn at the foot of the transcript as it comes: the text it drew last and its lines, the width and look they were drawn for,
// and when that drawing began and how long it took
type pacing struct {
	text  string
	lines []string
	width int
	look  theme.ID
	at    time.Time
	took  time.Duration
}

// Times as long as the last drawing of a stream took that the next one waits at least, so a block still open that is costly to draw, such
// as a long piece of code being written, is drawn again less often rather than slowing every frame
const paceFactor = 4

// Lines of the text from its stream: those drawn last while the text only grew since and the wait the last drawing earned is not over,
// the window drawn again once it is. Else drawn now, at once for a text that started over or another width or look
func (c *chat) paced(p *pacing, s *render.Stream, text string, w int, look theme.Theme) []string {
	if p.lines != nil && p.width == w && p.look == look.ID() && len(text) > len(p.text) && strings.HasPrefix(text, p.text) {
		if due := p.at.Add(paceFactor * p.took); time.Now().Before(due) {
			if c.dueAt.IsZero() || due.Before(c.dueAt) {
				c.dueAt = due
			}
			return p.lines
		}
	}
	began := time.Now()
	p.lines = s.Lines(c.markdown, text, w, look)
	p.text, p.width, p.look, p.at, p.took = text, w, look.ID(), began, time.Since(began)
	return p.lines
}

// drawer lays out one part's rows, or the live tail's rows after the rows before it. Every block is space.Gap rows apart from the block
// before it, puts its mark in its mark column and its text space.Lead past that. A fold's body is drawn one nest step of space.Lead in from
// its head, so its mark or bar sits under the start of the head's text, and space.Gap rows under the head.
type drawer struct {
	c    *chat
	w    int
	look theme.Theme
	rows []row
	// part is the part that owns the rows and their folds. It is nil when the drawer lays out the live tail.
	part *part
	// depth is the number of nest steps the block being drawn sits in.
	depth int
	// opening is true while the next block starts a part of its own in the live tail, so it is spaced from the rows before it as parts are.
	opening bool
}

// indent is the run of blanks that sets a row's text at space.Lead, past the mark column.
var indent = strings.Repeat(" ", space.Lead)

// apart is the run of blanks between a title and its details on one row, the gap between two cells in a row.
var apart = strings.Repeat(" ", render.ColumnGap)

// markCell returns the mark followed by the blanks that bring the text after it to space.Lead, the blanks alone for no mark.
func markCell(mark string) string {
	return mark + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(mark), 1))
}

// hanging lays the text out wrapped to the width past the head: the head before its first row and as many blanks before every other row,
// each row painted on its own so its style holds when it wraps. A nil paint leaves the text unchanged. A width that can't hold the head and
// one column of text leaves the head out whole, and the text wraps from the row's first column, so the text never runs past the width. A
// carriage return in the text is a blank, because a terminal would take it back to the row's first column, over the head.
func hanging(head, text string, w int, paint func(string) string) []string {
	width := ansi.StringWidth(head)
	if w-width < 1 {
		head, width = "", 0
	}
	text = strings.ReplaceAll(text, "\r", " ")
	parts := strings.Split(render.Wrap(text, max(w-width, 1)), "\n")
	pad := strings.Repeat(" ", width)
	for i, part := range parts {
		if paint != nil {
			part = paint(part)
		}
		if i == 0 {
			parts[i] = head + part
		} else {
			parts[i] = pad + part
		}
	}
	return parts
}

// atLead lays the text out at space.Lead wrapped to the width, the mark in the mark column of its first row.
func atLead(mark, text string, w int, paint func(string) string) []string {
	return atDepth(0, mark, text, w, paint)
}

// atDepth lays the text out depth nest steps of space.Lead in, wrapped to the width: the mark in that level's mark column on the first row,
// where the level above starts its text, and the text space.Lead past the mark.
func atDepth(depth int, mark, text string, w int, paint func(string) string) []string {
	return hanging(strings.Repeat(" ", depth*space.Lead)+markCell(mark), text, w, paint)
}

// hangs reports whether a markdown row starts with a mark that belongs in the mark column: a symbol one cell wide and a space, as a
// notice opens with a check or a warning. Box drawing marks such as the bar of a quote are left at space.Lead, so only a message the user
// sent has its bar in the mark column.
func hangs(line string) (string, bool) {
	plain := ansi.Strip(line)
	r, size := utf8.DecodeRuneInString(plain)
	if !unicode.Is(unicode.So, r) || r >= 0x2500 && r <= 0x257f || ansi.StringWidth(string(r)) != space.Mark ||
		!strings.HasPrefix(plain[size:], " ") {
		return "", false
	}
	return string(r), true
}

// indented sets markdown rows at space.Lead. A row that opens a paragraph with a mark, and each row after it that starts with the same
// mark, hangs that mark in the mark column.
func indented(lines []string) []string {
	out := make([]string, len(lines))
	hung := ""
	for i, line := range lines {
		if strings.TrimSpace(ansi.Strip(line)) == "" {
			out[i], hung = "", ""
			continue
		}
		mark, ok := hangs(line)
		opens := i == 0 || out[i-1] == ""
		if ok && (opens || mark == hung) {
			out[i], hung = line, mark
			continue
		}
		out[i], hung = indent+line, ""
	}
	return out
}

// pad returns the blanks that set a row at the current block's mark column.
func (d *drawer) pad() string { return strings.Repeat(" ", d.depth*space.Lead) }

// span returns the columns from the current block's mark column to the pane's last text column.
func (d *drawer) span() int { return max(d.w-d.depth*space.Lead, 1) }

// body returns the columns the text of the block being drawn takes from its text column. A narrow span, one without room for the mark
// column and a column of text past space.Lead, gives the text the full span from the mark column, and the block's marks and bars are left
// out whole.
func (d *drawer) body() int {
	if d.narrow() {
		return d.span()
	}
	return d.span() - space.Lead
}

// narrow reports whether the block's span is too narrow for a column of text past space.Lead.
func (d *drawer) narrow() bool { return d.span() <= space.Lead }

// indented sets markdown rows at the block's text column, or leaves them at its mark column in a narrow span.
func (d *drawer) indented(lines []string) []string {
	if d.narrow() {
		return lines
	}
	return indented(lines)
}

// nested draws a fold's body one nest step in from the fold's head.
func (d *drawer) nested(draw func()) {
	d.depth++
	defer func() { d.depth-- }()
	draw()
}

// gap puts space.Gap blank rows before a block that follows other rows: between blocks in a part at the comfortable density, before a
// separate part in the live tail at every density but the dense one, and after a box's edge at every density.
func (d *drawer) gap() {
	room := d.roomy()
	if d.opening {
		room, d.opening = d.c.spaced(), false
	}
	if len(d.rows) > 0 && (room || d.rows[len(d.rows)-1].edge) {
		d.rows = append(d.rows, make([]row, space.Gap)...)
	}
}

// edge puts space.Gap blank rows after the rows so far at every density, unless they end in that many blank rows already: the gap that
// parts a box's edge from the text above it.
func (d *drawer) edge() {
	blank := 0
	for k := len(d.rows) - 1; k >= 0 && blank < space.Gap && d.rows[k].text == "" && !d.rows[k].edge; k-- {
		blank++
	}
	if len(d.rows) > 0 {
		d.rows = append(d.rows, make([]row, space.Gap-blank)...)
	}
}

// add adds a row of text, space.Gap rows under a box's edge when the row before is part of the box.
func (d *drawer) add(text string) {
	if text != "" && len(d.rows) > 0 && d.rows[len(d.rows)-1].edge {
		d.rows = append(d.rows, make([]row, space.Gap)...)
	}
	d.rows = append(d.rows, row{text: text})
}

// adds adds rows as they are laid out.
func (d *drawer) adds(rows []string) {
	for _, text := range rows {
		d.add(text)
	}
}

// lay adds rows laid out from a mark column, set at the current block's mark column. A blank row stays blank.
func (d *drawer) lay(rows []string) {
	pad := d.pad()
	for _, text := range rows {
		if text != "" {
			text = pad + text
		}
		d.add(text)
	}
}

// text adds the text at the block's text column wrapped to the pane, with the mark in the first row's mark column, and paints every row.
func (d *drawer) text(mark, text string, paint func(string) string) {
	d.lay(atLead(mark, text, d.span(), paint))
}

// fold adds a fold's rows, drawn open or folded and laid out from a mark column. Each row toggles the fold from its drawn state and draws
// its part again.
func (d *drawer) fold(rows []string, id string, open bool) {
	p := &d.c.painted
	if d.part != nil {
		p.owner[id] = *d.part
	}
	p.opens[id] = open
	pad := d.pad()
	for _, text := range rows {
		d.add(pad + text)
		d.rows[len(d.rows)-1].fold = id
	}
}

// foldText adds a fold that says the text in dim beside its mark.
func (d *drawer) foldText(text, id string, open bool) {
	d.fold(atLead(d.dim(d.mark(open)), text, d.span(), d.dim), id, open)
}

// Text in the dim color of the look
func (d *drawer) dim(text string) string { return render.Dim(text, d.look) }

// Mark of a fold, open or folded
func (d *drawer) mark(open bool) string {
	if open {
		return d.look.Glyphs.Down
	}
	return d.look.Glyphs.Bullet
}

// prose adds markdown rows at the block's text column, a block apart from the one before.
func (d *drawer) prose(lines []string) {
	d.gap()
	d.lay(d.indented(lines))
}

// quote adds the markdown rows for a user's message, its quote bar in the mark column, a block apart from the block before.
func (d *drawer) quote(lines []string) {
	d.gap()
	d.lay(lines)
}

// block adds lines of text beside a bar in the mark column, wrapped at the block's text column, in the bad color for a failure. A tab
// takes the columns up to its next stop. A narrow span leaves the bar out, so no text is ever drawn right beside it.
func (d *drawer) block(lines []string, bad bool) {
	look := d.look
	bar := d.pad() + markCell(render.Dim(look.Glyphs.Bar, look))
	if d.narrow() {
		bar = d.pad()
	}
	for _, line := range lines {
		// A program that drew over its line with carriage returns left the text after the last of them, which never reaches the bar
		line = ansi.Strip(strings.TrimRight(line, "\r"))
		if at := strings.LastIndex(line, "\r"); at >= 0 {
			line = line[at+1:]
		}
		for _, part := range strings.Split(ansi.Hardwrap(render.Untab(line), d.body(), true), "\n") {
			if bad {
				part = render.Bad(part, look)
			}
			d.add(bar + part)
		}
	}
}

// thinking adds reasoning under its own fold, its body one nest step in, and reads its lines only while it shows them.
func (d *drawer) thinking(id string, lines func() []string) {
	c := d.c
	if c.thinking == agentconfig.ThinkingHidden {
		return
	}
	open := c.open(id, c.thinking == agentconfig.ThinkingOpen)
	d.gap()
	d.foldText("Reasoning", id, open)
	if !open {
		return
	}
	d.nested(func() {
		d.gap()
		if d.part != nil {
			// Reasoning that ended shows its first lines unless Whole reasoning is on (display.go)
			d.reasoned(id, d.indented(lines()))
			return
		}
		d.lay(d.indented(lines()))
	})
}

// presented adds a result in its view's form: the head, which folds the rows under it one nest step in when it has rows, each picture drawn
// before its row. While folded, a view that keeps a preview shows its first rows under the head and a row counting the rest, which opens
// the fold.
// While open, a view with rows standing for a kept file shows every line in that file once it is read. The caller makes the shown rows for
// the width that inner returns.
func (d *drawer) presented(id string, shown *toolsapp.Shown) {
	if len(shown.Rows) == 0 && len(shown.Pictures) == 0 && len(shown.Kept) == 0 {
		d.text("", shown.Head, nil)
		return
	}
	open := d.c.open(id, shown.Open)
	head := shown.Head
	if !open && shown.Folded != "" {
		head = shown.Folded
	}
	d.fold(atLead(d.dim(d.mark(open)), head, d.span(), nil), id, open)
	if !open {
		if keep := min(shown.Keep, len(shown.Rows)); keep > 0 && keep < len(shown.Rows) {
			d.nested(func() {
				d.gap()
				for _, line := range shown.Rows[:keep] {
					d.text("", line, nil)
				}
				d.foldText(strs.Count(len(shown.Rows)-keep, "more line"), id, false)
			})
		}
		return
	}
	rows := shown.Rows
	if len(shown.Kept) > 0 {
		rows = d.kept(id, shown)
	}
	d.nested(func() {
		d.gap()
		at := 0
		for i, line := range rows {
			for ; at < len(shown.Pictures) && shown.Pictures[at].At <= i; at++ {
				d.picture(d.pictureOf(shown.Pictures[at]))
			}
			d.text("", line, nil)
		}
		for ; at < len(shown.Pictures); at++ {
			d.picture(d.pictureOf(shown.Pictures[at]))
		}
	})
}

// keptFile is a file that keeps a tool's full output, as far as the window read it: its lines once read, or why it could not be read.
type keptFile struct {
	lines   []string
	err     error
	reading bool
}

// kept returns a view's rows with each kept file's lines in place of the rows the file stands for, once the file is read. Until then the run is
// unchanged, and a dim line under it says the file is being read: the reading starts off the UI loop and draws the fold's part again when
// it ends. A file this window can't read keeps its run, with a dim line under it naming the file and the reason. Only views without kept
// files have pictures, so the row numbers in their pictures stay right.
func (d *drawer) kept(id string, shown *toolsapp.Shown) []string {
	c := d.c
	var rows []string
	at := 0
	for _, run := range shown.Kept {
		from, to := min(max(run.From, at), len(shown.Rows)), min(max(run.To, run.From), len(shown.Rows))
		rows = append(rows, shown.Rows[at:from]...)
		at = max(to, from)
		file, ok := c.keptFiles[run.Path]
		if !ok {
			file = &keptFile{reading: true}
			if c.keptFiles == nil {
				c.keptFiles = map[string]*keptFile{}
			}
			c.keptFiles[run.Path] = file
			path := run.Path
			go func() {
				data, err := os.ReadFile(path)
				var lines []string
				if err == nil {
					lines = toolsapp.Text(strings.ToValidUTF8(string(data), "�"))
				}
				c.kit.ApplyTo(c, func() tea.Cmd {
					file.lines, file.err, file.reading = lines, err, false
					c.restyle(id)
					return nil
				})
			}()
		}
		switch {
		case file.reading:
			rows = append(append(rows, shown.Rows[from:at]...), d.dim("Reading the full text from "+run.Path+"..."))
		case file.err != nil:
			rows = append(append(rows, shown.Rows[from:at]...),
				d.dim("This window could not read the full text in "+run.Path+". "+strs.Full(tui.Reason(file.err))))
		default:
			rows = append(rows, file.lines...)
		}
	}
	return append(rows, shown.Rows[at:]...)
}

// inner returns the columns the rows that a view's head folds take, one nest step in from the block being drawn.
func (d *drawer) inner() int { return max(d.body()-space.Lead, 1) }

// result adds a result as its text: its first lines, and a fold for the rest of a long one right under them. A result saved to a file for
// being too long shows in the saved-result view, and a result replaced by the repeat note for the model says it repeats the earlier result.
func (d *drawer) result(id string, message *sessionsv1.Message) {
	text := tools.Unwrapped(message.GetText())
	switch {
	case message.GetShown() == "" && !message.GetFailed():
		if saved := toolsapp.Saved(toolsapp.Call{Result: text}, d.look); saved != nil {
			d.presented(id, saved)
			return
		}
		if tools.Repeat(text) {
			d.text("", "The same as its result before", d.dim)
			return
		}
	}
	lines := strings.Split(strings.TrimRight(outcome(message), "\n"), "\n")
	if len(lines) <= preview {
		d.block(lines, message.GetFailed())
		return
	}
	if d.c.open(id, d.c.expanded || d.c.verbose()) {
		d.block(lines, message.GetFailed())
		d.foldText("Show less", id, true)
		return
	}
	d.block(lines[:preview], message.GetFailed())
	d.foldText(fmt.Sprintf("%d more lines", len(lines)-preview), id, false)
}

// entry adds an entry's rows: a notice, a user's message, a result without a call, or a reply with its reasoning and its calls.
func (d *drawer) entry(i int) {
	c, t := d.c, &d.c.log
	e := &t.entries[i]
	if e.message == nil {
		d.prose(c.markup(e.notice, d.body()))
		return
	}
	id := strconv.Itoa(i)
	switch e.message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		// A message the agent sent itself for the model alone, such as the request to sum up at the step limit, is not shown
		if e.message.GetDisplay() != "hidden" {
			// A message sent with long pastes folded shows as typed, a fold under it for each paste (pastes.go)
			if !d.pasted(id, e.message) {
				d.quote(c.markup("> "+strings.ReplaceAll(e.message.GetText(), "\n", "\n> "), d.span()))
			}
			d.attached(e.message)
			d.images(e.message)
		}
	case sessionsv1.Role_ROLE_TOOL:
		if !e.answered {
			d.gap()
			d.result(id+":result", e.message)
			d.flagged(e.message)
		}
	default:
		if reasoning := e.message.GetReasoning(); reasoning != "" {
			d.thinking(id+":thinking", func() []string { return c.markup(reasoning, d.body()) })
		}
		// What a turn held for the hooks that rewrite replies said before its tool calls is never shown
		if e.message.GetText() != "" && e.message.GetDisplay() != "withheld" && c.said(len(e.message.GetToolCalls())) {
			d.prose(c.markup(e.message.GetText(), d.body()))
		}
		// A call through tool search shows as a call of the tool it runs
		for k, call := range e.message.GetToolCalls() {
			d.call(e, i, k, tools.Shown(call))
		}
	}
}

// call adds a tool call's rows: its head with its title and arguments, and its body one nest step in under the head: the full arguments
// while the call is unfolded, then its result in its view's form, its text or a running call's line, then the scanner's findings in the
// result.
func (d *drawer) call(e *entry, i, k int, call *sessionsv1.ToolCall) {
	if !d.shows(e, k) {
		return
	}
	c, t, look := d.c, &d.c.log, d.look
	id := strconv.Itoa(i) + ":" + strconv.Itoa(k)
	var answer *sessionsv1.Message
	if at := e.answers[k]; at >= 0 {
		answer = t.entries[at].message
	}
	tool := c.tools[call.GetName()]
	summary, whole := arguments(call.GetArguments(), tool.GetSubject())
	// A tool that names a view shared by tools of its kind, such as the tools of an MCP server, is shown by that one
	view, viewed := c.view(cmp.Or(tool.GetView(), call.GetName()))
	made := toolsapp.Call{Arguments: call.GetArguments(), Result: answer.GetText(), Failed: answer.GetFailed(), Ended: !t.busy || e.reply < t.last(),
		Display: answer.GetShown(), Settings: c.desk.shown}
	if viewed && view.Line != nil {
		summary = cmp.Or(view.Line(made), summary)
	}
	// The call's glyph and title are its text at space.Lead. The mark column has the fold's mark when the call folds
	name := render.Heading(cmp.Or(tool.GetTitle(), call.GetName()), look)
	head := render.ToolGlyph(tool.GetIcon(), look) + " " + name
	if answer.GetFailed() {
		head = render.Bad(look.Glyphs.Fail, look) + " " + name
	}
	if summary != "" {
		head += apart + summary
	}
	d.gap()
	open := false
	if whole == nil {
		d.text("", head, nil)
	} else {
		open = c.open(id+":call", c.expanded || c.verbose())
		d.fold(atLead(d.dim(d.mark(open)), head, d.span(), nil), id+":call", open)
	}
	d.nested(func() {
		if open {
			d.gap()
			d.block(whole(d.body(), look), false)
		}
		switch {
		case answer != nil && viewed && view.Result != nil:
			// A view for one call per tool also shows an older call's failure, because a later result does not repeat it
			latest, ok := t.latest[newest{reply: e.reply, tool: call.GetName()}]
			if !view.Latest || answer.GetFailed() || ok && latest == (callAt{entry: i, call: k}) {
				if shown := view.Result(made, d.inner(), look); shown != nil {
					d.gap()
					d.presented(id+":result", shown)
				}
			}
		case answer != nil:
			d.gap()
			d.result(id+":result", answer)
		case t.running():
			d.gap()
			d.text("", running(t.progress[call.GetId()]), d.dim)
		}
		// The injected-instruction scanner's findings go under the result (flagged.go)
		d.flagged(answer)
	})
}

// markup returns the markdown's lines wrapped at w columns, each text rendered once for each width while the pane's width and the look stay
// the same. A reply or its reasoning that a stream drew during its arrival is taken from that stream after it ended, which renders only the
// text after its last drawing.
func (c *chat) markup(text string, w int) []string {
	of := markdownOf{text: text, width: w}
	if kept, ok := c.rendered[of]; ok {
		kept.used = c.markGen
		return kept.lines
	}
	look, t := c.kit.Env.Theme, &c.log
	var lines []string
	switch {
	case t.text.Len() == 0 && c.liveReply.text != "" && strings.HasPrefix(text, c.liveReply.text):
		lines = c.streaming.Lines(c.markdown, text, w, look)
	case t.reasoning.Len() == 0 && c.liveThought.text != "" && strings.HasPrefix(text, c.liveThought.text):
		lines = c.thought.Lines(c.markdown, text, w, look)
	default:
		lines = c.markdown.Lines(text, w, look)
	}
	if c.rendered == nil {
		c.rendered = map[markdownOf]*markdownLines{}
	}
	c.rendered[of] = &markdownLines{lines: lines, used: c.markGen}
	return lines
}

// Line of a call still running: how far it got and what it does now, as far as its tool tells
func running(p *agentv1.Progress) string {
	if p == nil {
		return "Running..."
	}
	line := "Running..."
	switch {
	case p.Total != nil && p.GetTotal() > 0:
		line += fmt.Sprintf(" %d%%", int(math.Round(min(max(p.GetProgress()/p.GetTotal(), 0), 1)*100)))
	case p.GetProgress() > 0:
		line += fmt.Sprintf(" %g", p.GetProgress())
	}
	if message := strings.TrimSpace(p.GetMessage()); message != "" {
		line += " · " + message
	}
	return line
}

// How the window shows the calls of the tool, false when they are shown as their text
func (c *chat) view(tool string) (toolsapp.View, bool) {
	if c.desk.views == nil {
		return toolsapp.View{}, false
	}
	return c.desk.views.View(tool)
}

func (c *chat) open(id string, otherwise bool) bool {
	if open, set := c.folds[id]; set {
		return open
	}
	return otherwise
}

// What the user reads of a tool's result: what the tool said they are shown in its place, unless that is data for a view rather than
// words, otherwise the error of a failure as a sentence, otherwise its text
func outcome(message *sessionsv1.Message) string {
	if shown := strings.TrimSpace(message.GetShown()); shown != "" && !strings.HasPrefix(shown, "{") && !strings.HasPrefix(shown, "[") &&
		!strings.HasPrefix(shown, "data:") {
		return shown
	}
	if message.GetFailed() {
		if said := failureOf(message.GetText()); said != "" {
			return said
		}
	}
	return message.GetText()
}

// Error a failed result names, as a sentence, empty when its text names none. Kept by the text, as a result is drawn again each time
// its part is
func failureOf(text string) string {
	key := readKey{sum: maphash.String(readSeed, text), size: len(text)}
	if said, ok := failuresRead.get(key); ok {
		return said
	}
	var failure struct {
		Error string `json:"error"`
	}
	said := ""
	if json.Unmarshal([]byte(text), &failure) == nil && failure.Error != "" {
		said = strs.Full(failure.Error)
	}
	failuresRead.put(key, said)
	return said
}

// What a text was read for: a sum of it and its length, which stand for the text so that keeping what was read of a long one does not
// keep the text, and for the arguments of a call the argument that names their subject
type readKey struct {
	sum     uint64
	size    int
	subject string
}

var readSeed = maphash.MakeSeed()

// Most readings kept of each kind before they are all let go of
const readingsKept = 4096

// What was read of texts, by what each was read for, never more than readingsKept of them
type readings[T any] struct {
	mu   sync.Mutex
	kept map[readKey]T
}

func (r *readings[T]) get(key readKey) (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	read, ok := r.kept[key]
	return read, ok
}

func (r *readings[T]) put(key readKey, read T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kept == nil || len(r.kept) >= readingsKept {
		r.kept = map[readKey]T{}
	}
	r.kept[key] = read
}

// The line that sums up the arguments of a call, and whether there is more to them than the line
type argumentSum struct {
	first string
	more  bool
}

// Longest line of a sum that is kept, a longer one being read again each time
const sumKept = 512

var (
	failuresRead  readings[string]
	argumentsRead readings[argumentSum]
)

// Line that sums up the arguments of a call, the subject argument when the tool names one and otherwise the first text argument, and the
// arguments in full when there is more to them than that line, laid out at a width only when they are shown. nil when the line is all of
// them
func arguments(raw, subject string) (string, func(width int, look theme.Theme) []string) {
	whole := func(width int, look theme.Theme) []string { return toolsapp.Arguments(raw, width, look) }
	// A call is drawn again each time its part is, and its arguments are read once
	key := readKey{sum: maphash.String(readSeed, raw), size: len(raw), subject: subject}
	if sum, ok := argumentsRead.get(key); ok {
		if !sum.more {
			return sum.first, nil
		}
		return sum.first, whole
	}
	first, more := summed(raw, subject)
	if len(first) <= sumKept {
		argumentsRead.put(key, argumentSum{first: first, more: more})
	}
	if !more {
		return first, nil
	}
	return first, whole
}

// summed reads a call's arguments for the line that sums them up, and reports whether they have more than that line.
func summed(raw, subject string) (string, bool) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return strings.TrimSpace(raw), false
	}
	summary, named, fields := "", false, 0
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			break
		}
		var value any
		if err := decoder.Decode(&value); err != nil {
			break
		}
		fields++
		text, ok := value.(string)
		switch {
		case !ok || named:
		case subject != "" && key == subject:
			summary, named = text, true
		case summary == "":
			summary = text
		}
	}
	// A text of many lines shows its first line and a count of the rest, which the call's fold shows in full with every argument
	first, rest, cut := strings.Cut(summary, "\n")
	if cut {
		first += " · " + strs.Count(strings.Count(rest, "\n")+1, "more line")
	}
	return first, fields > 1 || cut
}
