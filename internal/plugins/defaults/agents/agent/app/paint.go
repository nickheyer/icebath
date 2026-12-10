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
	"github.com/nickheyer/icebath/v2/pkg/display"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Lines of a tool's result shown before the rest folds away
const preview = 12

// partEntry, partAside and partRun are the transcript part kinds. The window draws each part separately
const (
	partEntry = iota
	partAside
	partRun
)

// part is one transcript part that the window draws: an entry, an aside or a line that the user ran, with its index among the parts of the
// same kind
type part struct {
	kind, index int
}

// orderMark marks the point in the part order just past its last entry: the counts of parts, entries, asides and line runs before that
// point. A new entry or aside can move only the parts after that point
type orderMark struct {
	parts, entries, asides, runs int
}

// paintKey has the inputs for drawing every part, and a change to any input draws every part again: the width, the look, how reasoning and
// calls fold, and the versions of the tools and settings that the views read
type paintKey struct {
	width    int
	look     theme.ID
	thinking string
	expanded bool
	tools    int
	shown    int
	// The Session display settings for times beside messages, room between parts and tool lines (display.go)
	display displayLook
}

// drawing has the drawn rows for a part and, for a line run, the line version that the rows show
type drawing struct {
	rows    []row
	drawn   bool
	version int
}

// painting records how the window drew its transcript, so a frame redraws only what changed: the rows for each part, the parts in order,
// all part rows in sequence, and the live tail after them
type painting struct {
	key   paintKey
	parts []part
	mark  orderMark
	// entryAt, asideAt and runAt have the place in parts for each entry, aside and line run, or -1 when that part has no place
	entryAt, asideAt, runAt []int
	entries, asides         []drawing
	runs                    map[*lineRun]drawing
	// starts has the index in rows where each part begins, including the blank rows that separate it from the part before
	starts []int
	// rows has the settled part rows, then the live tail rows. settled counts the settled rows, turns has the first row for each turn that
	// the user started, which the scrollbar ticks, and laid counts the layouts and grows each time the rows are laid out again
	rows    []row
	settled int
	turns   []int
	laid    int
	// owner has the part that draws each fold, so toggling a fold redraws only that part, and opens records whether each fold was drawn open
	owner map[string]part
	opens map[string]bool
	// Parts drawn again for what the window changed in them, whether every part is drawn again, and whether the lines run moved among them
	stale     map[part]bool
	all       bool
	runsMoved bool
	// stop is the key that stops a running line, written the way the line rows show it
	stop string
	// fresh reports whether the painting started over and has not finished its layout, and began is when it started over. view is the
	// transcript view, which keeps the rows from before the restart until the layout finishes. collect reports whether markdown for removed
	// messages is dropped once the layout finishes
	fresh   bool
	began   time.Time
	view    laidOut
	collect bool
	// Parts that drew rows standing in for a picture still being laid out, which are drawn again once pictures came ready, and the count
	// of the pictures that had come ready when the parts were last looked over
	pending map[part]bool
	ready   uint64
}

// layoutBudget is the maximum time that one window drawing spends laying out parts. The next frames continue from where it stopped, so a
// long transcript laid out in full never blocks the UI loop. That happens when a long session opens, when the width or the look changes, when
// every call folds, or when many parts arrived while the window was hidden
const layoutBudget = 8 * time.Millisecond

// laidOut has the transcript rows that the window shows: the rows, how many rows come before the live tail, and the first row for each turn
// that the user started
type laidOut struct {
	rows    []row
	settled int
	turns   []int
}

// markdownLines has the drawn markdown lines for a text, and the transcript drawing generation that last read them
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

// rewrap swaps the markdown cache when the width or look changes: it restores the markdown drawn earlier for the width and look in key, and
// keeps the markdown for the previous width and look in turn. So when a window opens beside this window and closes again, the transcript
// markdown is not drawn again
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
			// Messages were removed or rewritten. Their markdown is dropped once every kept part has read its markdown again, and the
			// markdown kept for another width or look is dropped at once
			collect = true
			c.markGen++
			c.drawnBefore = markdownAt{}
		}
		// The layout count continues, so a scrollbar drawn for an earlier layout is never mistaken for a layout in this painting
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
		// A painting that started over shows the earlier window rows until its layout finishes, or the opening line when there were no
		// earlier rows. A painting that only grew shows the parts laid out so far, and the parts after them arrive over the next frames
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

// unpaint forgets the rows for a part and returns its place among the parts, or the part count when the part has no place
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

// restyle redraws the part that owns a fold after the fold was toggled
func (c *chat) restyle(id string) {
	if owner, ok := c.painted.owner[id]; ok {
		c.painted.stale[owner] = true
	}
}

// order lays out the part order after the mark, or the full order from a zero mark: the asides noted before each entry and the lines that
// the user ran before an entry come ahead of that entry, and the asides and lines after the last entry come after it. It returns the first
// place with a part that differs from the part there before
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

// placed sets the place for index to at, and fills every earlier place that was never set with -1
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
		// An aside can show a command answer, which can quote stored titles, ids and text
		d.prose(c.markup(safe(t.asides[pt.index].text), d.body()))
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
// so each gets the gap between parts above it, and the reply gets the gap between blocks under its reasoning. The streams go through
// safe like the settled messages (entry), so a reply that ends draws the same text it streamed.
func (c *chat) tail(w int) {
	p, t := &c.painted, &c.log
	look := c.kit.Env.Theme
	d := &drawer{c: c, w: w, look: look, rows: p.rows[:p.settled], opening: true}
	c.dueAt = time.Time{}
	if t.reasoning.Len() > 0 {
		d.thinking("live:thinking", func() []string {
			return c.paced(&c.liveThought, &c.thought, safe(t.reasoning.String()), d.body(), look)
		})
	}
	if t.text.Len() > 0 {
		d.prose(c.paced(&c.liveReply, &c.streaming, safe(t.text.String()), d.body(), look))
	}
	// The subagents and the activity show unless their parts are hidden (display.go)
	if c.fold(agentconfig.PartSubagents) != display.FoldHidden {
		if spawned := c.spawnRows(w); len(spawned) > 0 {
			d.opening = true
			d.gap()
			d.rows = append(d.rows, spawned...)
		}
	}
	working := c.fold(agentconfig.PartActivity) != display.FoldHidden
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

// pacing tracks a stream drawn at the transcript foot while it arrives: the text that it drew last and its lines, the width and look for
// those lines, and when that drawing began and how long it took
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

// paced returns the lines for the text from its stream. While the text only grew since the last drawing and the wait that drawing earned is
// not over, it returns the lines drawn last and schedules a redraw for the end of the wait. Otherwise it draws the lines at once, which
// covers a text that started over and a new width or look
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

// markCell returns the mark followed by the blanks that bring the text after it to space.Lead, or only the blanks when the mark is empty.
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

// atLead lays the text out at space.Lead wrapped to the width, with the mark in the first row's mark column.
func atLead(mark, text string, w int, paint func(string) string) []string {
	return atDepth(0, mark, text, w, paint)
}

// atDepth lays the text out depth nest steps of space.Lead in, wrapped to the width: the mark in that level's mark column on the first row,
// where the level above starts its text, and the text space.Lead past the mark.
func atDepth(depth int, mark, text string, w int, paint func(string) string) []string {
	return hanging(strings.Repeat(" ", depth*space.Lead)+markCell(mark), text, w, paint)
}

// hangs reports whether a markdown row starts with a mark that belongs in the mark column: a symbol one cell wide and a space, like the
// check or warning that opens a notice. Box drawing marks such as a quote bar stay at space.Lead, so only a user message has its bar in the
// mark column.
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

// dim paints the text in the dim color for the look
func (d *drawer) dim(text string) string { return render.Dim(text, d.look) }

// safe returns stored or untrusted text ready to draw with its line breaks kept: a title, a message, a goal, a question, a subagent's
// words or a tool's output. term.SanitizeDisplay removes the escape sequences and control characters that could clear the screen,
// retitle the window or hide a line behind a carriage return, and term.StripToolMetadata removes the bidi controls that would turn the
// text around and the TAG characters a terminal never shows.
func safe(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// safeLine returns stored or untrusted text ready to draw in one cell or on one row: safe, with every run of spaces and line breaks one
// space and none at its ends.
func safeLine(text string) string {
	return strs.Line(safe(text))
}

// mark returns the fold mark for an open or folded fold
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
// takes the columns up to its next stop. A narrow span leaves the bar out, so no text is ever drawn right beside it. The lines come from a
// tool, a stored session or a paste, so every escape sequence and control character goes before they are drawn.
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
		// The bell, a backspace, a C1 control or a byte that is not UTF-8 would still act on the terminal, and a bidi control or a TAG
		// character would turn the line around or hide words in it
		line = safe(line)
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

// kept returns a view's rows with each kept file's lines in place of the rows the file stands for, once the file is read. Until then the run
// is unchanged, and a dim line under it says the file is being read: the reading starts off the UI loop and draws the fold's part again when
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
		// The path comes from the stored tool result (toolsapp.Saved), and the reason quotes it
		switch {
		case file.reading:
			rows = append(append(rows, shown.Rows[from:at]...), d.dim("Reading the full text from "+safeLine(run.Path)+"..."))
		case file.err != nil:
			rows = append(append(rows, shown.Rows[from:at]...),
				d.dim("This window could not read the full text in "+safeLine(run.Path)+". "+safeLine(strs.Full(lang.Reason(file.err)))))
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

// entry adds an entry's rows: a notice, a user's message, a result without a call, or a reply with its reasoning and its calls. A session
// opened again replays its stored messages through these same rows, so the notice, the message text and the reasoning go through
// safe first: a stored message can never clear the screen, retitle the window, move the cursor, restyle the rows around it, turn its
// words around or hide words in TAG characters.
func (d *drawer) entry(i int) {
	c, t := d.c, &d.c.log
	e := &t.entries[i]
	if e.message == nil {
		d.prose(c.markup(safe(e.notice), d.body()))
		return
	}
	id := strconv.Itoa(i)
	switch e.message.GetRole() {
	case sessionsv1.Role_ROLE_USER:
		// A message that the agent sent itself only for the model, such as the request to sum up at the step limit, is not shown
		if e.message.GetDisplay() != "hidden" {
			// A message sent with long pastes folded shows as typed, a fold under it for each paste (pastes.go)
			if !d.pasted(id, e.message) {
				d.quote(c.markup("> "+strings.ReplaceAll(safe(e.message.GetText()), "\n", "\n> "), d.span()))
			}
			d.attached(e.message)
			d.images(e.message)
			// A message whose turn the provider's safety filter refused shows the notice of the refusal under it
			if notice := e.message.GetRefused(); notice != "" {
				d.gap()
				d.text("", safeLine(notice), d.dim)
			}
		}
	case sessionsv1.Role_ROLE_TOOL:
		if !e.answered {
			d.gap()
			d.result(id+":result", e.message)
			d.flagged(e.message)
		}
	default:
		if reasoning := safe(cmp.Or(e.message.GetShownReasoning(), e.message.GetReasoning())); reasoning != "" {
			d.thinking(id+":thinking", func() []string { return c.markup(reasoning, d.body()) })
		}
		if c.said(1) {
			for _, note := range e.message.GetCommentary() {
				if note = safe(note); note != "" {
					d.prose(c.markup(note, d.body()))
				}
			}
		}
		// Reply text that a turn withheld for the reply-rewriting hooks before its tool calls is never shown
		if text := safe(cmp.Or(e.message.GetShown(), e.message.GetText())); text != "" && e.message.GetDisplay() != "withheld" &&
			c.said(len(e.message.GetToolCalls())) {
			d.prose(c.markup(text, d.body()))
		}
		// A call through tool search is drawn like a direct call to the underlying tool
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
	shown := cmp.Or(call.GetShown(), call.GetArguments())
	summary, whole := arguments(shown, tool.GetSubject())
	// A tool that sets a view shared with similar tools, such as the tools on an MCP server, is shown with that shared view
	view, viewed := c.view(cmp.Or(tool.GetView(), call.GetName()))
	made := toolsapp.Call{Arguments: shown, Result: answer.GetText(), Failed: answer.GetFailed(), Ended: !t.busy || e.reply < t.last(),
		Display: answer.GetShown(), Settings: c.desk.shown}
	if viewed && view.Line != nil {
		summary = cmp.Or(view.Line(made), summary)
	}
	// The summary comes from the model's arguments, the name from the model and the title from a tool, which can be an MCP server, so
	// each is made safe to draw before it is styled
	summary = safe(summary)
	// The call's glyph and title are its text at space.Lead. The mark column has the fold's mark when the call folds
	name := render.Heading(safe(cmp.Or(tool.GetTitle(), call.GetName())), look)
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

// running returns the line for a running call: its progress and its current step, when its tool reports them. The step can come from an
// MCP server, so it is made safe to draw.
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
	if message := safeLine(p.GetMessage()); message != "" {
		line += " · " + message
	}
	return line
}

// view returns the view that the window uses for the tool calls, or false when they show as their text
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

// outcome returns the text that the user reads for a tool result: the shown text that the tool set in place of the result unless it is
// view data rather than words, otherwise the failure error as a sentence, otherwise the result text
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

// failureOf returns the error from a failed result as a sentence, or an empty string when the result text has no error. It caches the
// sentence by text, because a result is drawn again each time its part is drawn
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

// readKey identifies a read text by a hash and its length, so a cached reading for a long text does not keep the text. For call arguments
// it also has the subject argument name
type readKey struct {
	sum     uint64
	size    int
	subject string
}

var readSeed = maphash.MakeSeed()

// readingsKept is the maximum number of cached readings for each kind. A full cache is cleared before the next reading goes in
const readingsKept = 4096

// readings caches what was read from texts, keyed by readKey, with at most readingsKept entries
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

// argumentSum has the line that sums up the call arguments, and whether the arguments have more than that line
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

// arguments returns the line that sums up the call arguments: the subject argument when the tool sets a subject, and otherwise the first
// text argument. It also returns a function that lays out the full arguments at a width when they are shown, or nil when the arguments have
// nothing more than that line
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
