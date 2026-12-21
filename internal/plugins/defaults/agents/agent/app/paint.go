package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"maps"
	"math"
	"os"
	"slices"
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
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// preview is the number of tool result lines shown before collapsing the rest.
const preview = 12

// extensionCardDisplay identifies transcript rows holding JSON-encoded extension cards in Message.Shown.
const extensionCardDisplay = "extension_card"

// Transcript part kinds rendered independently by the window.
const (
	partEntry = iota
	partAside
	partRun
)

// part identifies a transcript component (entry, aside, or line run) by kind and slice index.
type part struct {
	kind, index int
}

// orderMark tracks the end position of already-ordered transcript parts.
type orderMark struct {
	parts, entries, asides, runs int
}

// paintKey captures all global display inputs that invalidate the full transcript layout.
type paintKey struct {
	width    int
	look     theme.ID
	thinking string
	expanded bool
	tools    int
	shown    int
	// Session display settings for timestamps, spacing, and tool lines (display.go).
	display displayLook
}

// drawing caches rendered rows and version for a single transcript part.
type drawing struct {
	rows    []row
	drawn   bool
	version int
}

// painting stores cached transcript part layouts, order indices, and incremental redraw state.
type painting struct {
	key   paintKey
	parts []part
	mark  orderMark
	// Part index lookup tables for entries, asides, and line runs, or -1 if unplaced.
	entryAt, asideAt, runAt []int
	entries, asides         []drawing
	runs                    map[*lineRun]drawing
	// Row offset in rows where each part begins.
	starts []int
	// Settled part rows, user turn row offsets for scrollbar ticks, and layout generation counter.
	rows    []row
	settled int
	turns   []int
	laid    int
	// Fold-to-part ownership map and current open state per fold ID.
	owner map[string]part
	opens map[string]bool
	// Parts marked stale, full-repaint flag, and line-run reorder flag.
	stale     map[part]bool
	all       bool
	runsMoved bool
	// Cached keybinding string for stopping a running command.
	stop string
	// Incremental layout state for large transcripts, preserving view until complete and triggering GC via collect.
	fresh   bool
	began   time.Time
	view    laidOut
	collect bool
	// Parts waiting on async image layout and the last observed ready generation.
	pending map[part]bool
	ready   uint64
}

// layoutBudget caps time spent laying out transcript parts per frame so the UI loop stays responsive.
const layoutBudget = 8 * time.Millisecond

// laidOut stores rendered transcript rows, settled row count, and turn offsets.
type laidOut struct {
	rows    []row
	settled int
	turns   []int
}

// markdownLines caches rendered markdown lines with a markGen timestamp for GC.
type markdownLines struct {
	lines []string
	used  int
}

// markdownAt caches rendered markdown lines for a specific pane width and theme.
type markdownAt struct {
	width int
	look  theme.ID
	lines map[markdownOf]*markdownLines
}

// markdownOf keys a cached markdown render by source text and wrap width.
type markdownOf struct {
	text  string
	width int
}

// rewrap swaps the active markdown cache with the previous width/theme cache to speed up resize toggling.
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

// laying reports whether transcript parts remain to be laid out in subsequent frames.
func (c *chat) laying() bool { return len(c.painted.starts) < len(c.painted.parts) }

// paint returns rendered transcript rows for width w, incrementally laying out stale or new parts within layoutBudget.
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
			// Mark kept markdown entries via markGen and drop the prior-width cache after edits.
			collect = true
			c.markGen++
			c.drawnBefore = markdownAt{}
		}
		// Preserve laid counter so scrollbars never confuse old and new layouts.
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
	// Redraw parts that had placeholder graphics finish async layout.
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
		// Show the previous layout during a full rebuild, or stream incremental additions as they finish.
		switch {
		case !p.fresh:
			p.view = laidOut{rows: p.rows, settled: p.settled, turns: p.turns}
		case p.view.settled == 0:
			var opening []row
			for _, text := range spinning(openingWords, p.began, w, look) {
				opening = append(opening, row{text: text, lead: led(w)})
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

// unpaint clears cached rows for pt and returns its part index, or len(p.parts) if unplaced.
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

// restyle marks the part owning fold id as stale.
func (c *chat) restyle(id string) {
	if owner, ok := c.painted.owner[id]; ok {
		c.painted.stale[owner] = true
	}
}

// order merges entries, asides, and line runs after mark and returns the first changed part index.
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

// placed assigns at to index in places, padding gaps with -1.
func placed(places []int, index, at int) []int {
	for len(places) <= index {
		places = append(places, -1)
	}
	places[index] = at
	return places
}

// layout renders and positions parts from index from within layoutBudget.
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

// turn reports whether pt is a visible user message that starts a conversation turn.
func (c *chat) turn(pt part) bool {
	if pt.kind != partEntry {
		return false
	}
	return prompted(c.log.entries[pt.index].message)
}

// draw returns cached or newly rendered rows for pt.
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
		// Sanitize aside text, which may contain command responses and stored titles.
		d.prose(c.markup(safe(t.asides[pt.index].text), d.body()))
		p.asides[pt.index] = drawing{rows: d.rows, drawn: true}
	case partRun:
		run := c.runs[pt.index]
		if kept, ok := p.runs[run]; ok && kept.version == run.version {
			return kept.rows
		}
		if run.liner.Shown != nil {
			if shown := run.liner.Shown(run.ran, d.inner(), d.look, p.stop); shown != nil {
				d.gap()
				d.presented(run.id, shown)
			}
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

// tail renders live streaming reasoning, reply text, active subagents, working indicator, and spinners.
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
	// Render subagent tree and activity indicator unless hidden.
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
		d.adds(spinning(e.text, e.since, w, look), led(w))
	}
	p.rows = d.rows
}

// spinning formats an active operation row with an optional spinner glyph.
func spinning(text string, since time.Time, w int, look theme.Theme) []string {
	mark := ""
	if spinner := render.Spinner(cards.SpinFrame(since), look); spinner != "" {
		mark = render.Cool(spinner, look)
	}
	return atLead(mark, text, w, func(part string) string { return render.Dim(part, look) })
}

// pacing tracks adaptive redraw throttling for a streaming markdown block.
type pacing struct {
	text  string
	lines []string
	width int
	look  theme.ID
	at    time.Time
	took  time.Duration
}

// paceFactor scales the previous render duration to throttle expensive streaming redraws.
const paceFactor = 4

// paced renders streaming markdown, throttling redraws while text only appends.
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

// drawer lays out transcript blocks with consistent mark-column alignment, indentation, and gaps.
type drawer struct {
	c    *chat
	w    int
	look theme.Theme
	rows []row
	// part is the owning transcript part (nil in the live tail).
	part *part
	// depth is the current nesting level in space.Lead increments.
	depth int
	// opening inserts a part-level gap before the next block in the live tail.
	opening bool
}

// indent pads text to align at space.Lead past the mark column: space.Lead spaces.
const indent = "  "

// apart separates a tool title from its summary on the same line: render.ColumnGap spaces.
const apart = "   "

// markCell formats mark padded to space.Lead columns.
func markCell(mark string) string {
	return mark + strings.Repeat(" ", max(space.Lead-ansi.StringWidth(mark), 1))
}

// hanging wraps text after head, painting each wrapped line and stripping carriage returns.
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

// headed returns how many cells of margin head leaves ahead of text hanging from it in a span w wide: its own width, or none when
// the span is too narrow to keep it.
func headed(head string, w int) int {
	if width := ansi.StringWidth(head); w-width >= 1 {
		return width
	}
	return 0
}

// led returns how many cells of margin a row laid by atLead in a span w wide opens with.
func led(w int) int { return headed(markCell(""), w) }

// atLead formats text at space.Lead with mark in the first row's mark column.
func atLead(mark, text string, w int, paint func(string) string) []string {
	return atDepth(0, mark, text, w, paint)
}

// atDepth formats text indented by depth levels of space.Lead.
func atDepth(depth int, mark, text string, w int, paint func(string) string) []string {
	return hanging(strings.Repeat(" ", depth*space.Lead)+markCell(mark), text, w, paint)
}

// hangs reports whether a markdown line begins with a single-cell symbol (excluding box-drawing runes) that belongs in the mark column.
func hangs(line string) (string, bool) {
	plain := ansi.Strip(line)
	r, size := utf8.DecodeRuneInString(plain)
	if !unicode.Is(unicode.So, r) || r >= 0x2500 && r <= 0x257f || ansi.StringWidth(string(r)) != space.Mark ||
		!strings.HasPrefix(plain[size:], " ") {
		return "", false
	}
	return string(r), true
}

// indented aligns markdown rows at space.Lead, hanging leading symbols in the mark column.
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

// pad returns the indentation string for the current nesting depth.
func (d *drawer) pad() string { return strings.Repeat(" ", d.depth*space.Lead) }

// span returns the available width from the current mark column to the right margin.
func (d *drawer) span() int { return max(d.w-d.depth*space.Lead, 1) }

// body returns the available text width, falling back to full span when too narrow for indentation.
func (d *drawer) body() int {
	if d.narrow() {
		return d.span()
	}
	return d.span() - space.Lead
}

// narrow reports whether span cannot accommodate indentation past space.Lead.
func (d *drawer) narrow() bool { return d.span() <= space.Lead }

// indented aligns markdown lines at the text column, or at the mark column when narrow.
func (d *drawer) indented(lines []string) []string {
	if d.narrow() {
		return lines
	}
	return indented(lines)
}

// nested executes draw at one additional level of indentation.
func (d *drawer) nested(draw func()) {
	d.depth++
	defer func() { d.depth-- }()
	draw()
}

// gap inserts space.Gap blank rows before a block when spacing is enabled or after a graphic edge.
func (d *drawer) gap() {
	room := d.roomy()
	if d.opening {
		room, d.opening = d.c.spaced(), false
	}
	if len(d.rows) > 0 && (room || d.rows[len(d.rows)-1].edge) {
		d.rows = append(d.rows, make([]row, space.Gap)...)
	}
}

// edge ensures space.Gap blank rows precede a graphic box.
func (d *drawer) edge() {
	blank := 0
	for k := len(d.rows) - 1; k >= 0 && blank < space.Gap && d.rows[k].text == "" && !d.rows[k].edge; k-- {
		blank++
	}
	if len(d.rows) > 0 {
		d.rows = append(d.rows, make([]row, space.Gap-blank)...)
	}
}

// add appends a text row, inserting space.Gap after a graphic edge.
func (d *drawer) add(text string) {
	if text != "" && len(d.rows) > 0 && d.rows[len(d.rows)-1].edge {
		d.rows = append(d.rows, make([]row, space.Gap)...)
	}
	d.rows = append(d.rows, row{text: text})
}

// put appends a text row that opens with lead cells of margin.
func (d *drawer) put(text string, lead int) {
	d.add(text)
	d.rows[len(d.rows)-1].lead = lead
}

// adds appends pre-laid-out rows that open with lead cells of margin.
func (d *drawer) adds(rows []string, lead int) {
	for _, text := range rows {
		d.put(text, lead)
	}
}

// lay indents non-blank rows to the current mark column. Each opens with lead cells of margin from there.
func (d *drawer) lay(rows []string, lead int) {
	pad := d.pad()
	for _, text := range rows {
		if text == "" {
			d.add(text)
			continue
		}
		d.put(pad+text, len(pad)+lead)
	}
}

// layIndented lays rows that drawer.indented aligned: one indented to the text column opens with that indent as margin, and one
// left with its own symbol in the mark column opens with none.
func (d *drawer) layIndented(rows []string) {
	pad := d.pad()
	for _, text := range rows {
		switch {
		case text == "":
			d.add(text)
		case !d.narrow() && strings.HasPrefix(text, indent):
			d.put(pad+text, len(pad)+len(indent))
		default:
			d.put(pad+text, len(pad))
		}
	}
}

// text wraps and appends text with mark in the mark column.
func (d *drawer) text(mark, text string, paint func(string) string) {
	d.lay(atLead(mark, text, d.span(), paint), led(d.span()))
}

// fold appends foldable rows and registers their owning part and open state.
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

// foldText appends a dimmed foldable label line.
func (d *drawer) foldText(text, id string, open bool) {
	d.fold(atLead(d.dim(d.mark(open)), text, d.span(), d.dim), id, open)
}

// dim applies the theme's dimmed foreground style.
func (d *drawer) dim(text string) string { return render.Dim(text, d.look) }

// safe strips terminal escape sequences, control chars, bidi controls, and TAG characters while preserving newlines.
func safe(text string) string {
	return term.CleanText(text)
}

// safeLine sanitizes untrusted text and collapses whitespace onto a single line.
func safeLine(text string) string {
	return strs.Line(safe(text))
}

// mark returns the fold indicator glyph for open or closed state.
func (d *drawer) mark(open bool) string {
	if open {
		return d.look.Glyphs.Down
	}
	return d.look.Glyphs.Bullet
}

// prose appends indented markdown lines with a preceding gap.
func (d *drawer) prose(lines []string) {
	d.gap()
	d.layIndented(d.indented(lines))
}

// quoteLead is how many cells a quoted line opens with before its text: the quote bar and the space after it.
const quoteLead = 2

// quote appends user message quote lines with a preceding gap.
func (d *drawer) quote(lines []string) {
	d.gap()
	d.lay(lines, quoteLead)
}

// block renders sanitized, wrapped lines beside a vertical bar (or bare when narrow).
func (d *drawer) block(lines []string, bad bool) {
	look := d.look
	bar := d.pad() + markCell(render.Dim(look.Glyphs.Bar, look))
	if d.narrow() {
		bar = d.pad()
	}
	for _, line := range lines {
		// Collapse carriage-return overwrites to the final visible segment.
		line = ansi.Strip(strings.TrimRight(line, "\r"))
		if at := strings.LastIndex(line, "\r"); at >= 0 {
			line = line[at+1:]
		}
		// Strip remaining terminal controls, bidi overrides, and TAG characters.
		line = safe(line)
		for _, part := range strings.Split(ansi.Hardwrap(render.Untab(line), d.body(), true), "\n") {
			if bad {
				part = render.Bad(part, look)
			}
			d.put(bar+part, ansi.StringWidth(bar))
		}
	}
}

// thinking renders collapsible reasoning blocks.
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
			// Collapse long completed reasoning blocks unless full reasoning is enabled.
			d.reasoned(id, d.indented(lines()))
			return
		}
		d.layIndented(d.indented(lines()))
	})
}

// presented renders a custom tool view with collapsible rows, previews, images, and kept output files.
func (d *drawer) presented(id string, shown *toolsapp.Shown) {
	if shown == nil {
		return
	}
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

// keptFile caches asynchronously loaded full tool output from disk.
type keptFile struct {
	lines   []string
	err     error
	reading bool
}

// kept replaces placeholder runs with full file contents loaded asynchronously.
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
		// Sanitize file paths and error reasons stored in tool results.
		switch {
		case file.reading:
			rows = append(append(rows, shown.Rows[from:at]...), d.dim("Loading full text from "+safeLine(run.Path)+"..."))
		case file.err != nil:
			rows = append(append(rows, shown.Rows[from:at]...),
				d.dim("Could not read full text from "+safeLine(run.Path)+". "+safeLine(strs.Full(lang.Reason(file.err)))))
		default:
			rows = append(rows, file.lines...)
		}
	}
	return append(rows, shown.Rows[at:]...)
}

// inner returns the nested content width inside a fold.
func (d *drawer) inner() int { return max(d.body()-space.Lead, 1) }

// result renders a tool result message, handling saved-file views, repeated outputs, and collapsible previews.
func (d *drawer) result(id string, message *sessionsv1.Message) {
	text := tools.Unwrapped(message.GetText())
	switch {
	case message.GetShown() == "" && !message.GetFailed():
		if saved := toolsapp.Saved(toolsapp.Call{Result: text}, d.look); saved != nil {
			d.presented(id, saved)
			return
		}
		if tools.Repeat(text) {
			d.text("", "Same as previous result", d.dim)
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

// entry renders a single transcript entry (notice, user message, orphaned tool result, or assistant reply).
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
		switch e.message.GetDisplay() {
		case "hidden":
			// Skip internal messages injected only for the model.
		case extensionCardDisplay:
			d.extensionCard(e.message)
		default:
			// Render messages with folded paste chips alongside expandable paste folds.
			if !d.pasted(id, e.message) {
				d.quote(c.markup("> "+strings.ReplaceAll(safe(e.message.GetText()), "\n", "\n> "), d.span()))
			}
			d.attached(e.message)
			d.images(e.message)
			// Display safety-filter refusal notice if present.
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
		// Omit reply text withheld by reply-rewriting hooks before tool calls.
		if text := safe(cmp.Or(e.message.GetShown(), e.message.GetText())); text != "" && e.message.GetDisplay() != "withheld" &&
			c.said(len(e.message.GetToolCalls())) {
			d.prose(c.markup(text, d.body()))
		}
		// Unwrap tool-search proxy calls to render the underlying tool.
		for k, call := range e.message.GetToolCalls() {
			d.call(e, i, k, tools.Shown(call))
		}
	}
}

// extensionCardPayload matches the JSON structure written by the server in Message.Shown for extension cards.
type extensionCardPayload struct {
	Extension string            `json:"extension"`
	Title     string            `json:"title"`
	ID        string            `json:"id"`
	Text      string            `json:"text"`
	Directive string            `json:"directive"`
	Attrs     map[string]string `json:"attrs"`
}

// cardOf reads the extension card an extension card row holds in Message.Shown, reporting false when it holds none.
func cardOf(message *sessionsv1.Message) (extensionCardPayload, bool) {
	var card extensionCardPayload
	raw := strings.TrimSpace(message.GetShown())
	if raw == "" || json.Unmarshal([]byte(raw), &card) != nil ||
		(card.Extension == "" && card.Title == "" && card.Text == "" && card.Directive == "" && len(card.Attrs) == 0) {
		return extensionCardPayload{}, false
	}
	return card, true
}

// prompted reports whether message is one a person sent: a user message that is neither kept from view nor an extension card.
func prompted(message *sessionsv1.Message) bool {
	shown := message.GetDisplay()
	return message.GetRole() == sessionsv1.Role_ROLE_USER && shown != "hidden" && shown != extensionCardDisplay
}

// extensionCard renders an attributed extension card from Message.Shown JSON, falling back to Message.Text.
func (d *drawer) extensionCard(message *sessionsv1.Message) {
	c, look := d.c, d.look
	card, ok := cardOf(message)
	if !ok {
		if fallback := safe(message.GetText()); fallback != "" {
			d.prose(c.markup(fallback, d.body()))
		}
		return
	}
	ext := safeLine(card.Extension)
	title := safeLine(card.Title)
	head := render.Cool(look.Glyphs.Info, look) + " "
	switch {
	case title != "" && ext != "":
		head += render.Heading(title, look) + apart + render.Dim(ext, look)
	case title != "":
		head += render.Heading(title, look)
	case ext != "":
		head += render.Heading(ext, look)
	default:
		head += render.Heading("Extension", look)
	}
	d.gap()
	d.text("", head, nil)
	d.nested(func() {
		if body := strings.TrimSpace(safe(card.Text)); body != "" {
			d.gap()
			d.prose(c.markup(body, d.body()))
		} else if fallback := strings.TrimSpace(safe(message.GetText())); fallback != "" && card.Directive == "" && len(card.Attrs) == 0 {
			d.gap()
			d.prose(c.markup(fallback, d.body()))
		}
		if directive := safeLine(card.Directive); directive != "" {
			d.gap()
			d.text("", directive, d.dim)
		}
		if len(card.Attrs) > 0 {
			keys := slices.Sorted(maps.Keys(card.Attrs))
			facts := make([]render.Fact, 0, len(keys))
			for _, k := range keys {
				label := safeLine(k)
				val := safeLine(card.Attrs[k])
				if label != "" && val != "" {
					facts = append(facts, render.Fact{Label: label, Value: val})
				}
			}
			if lines := render.Facts(facts, d.body(), look); len(lines) > 0 {
				d.gap()
				for _, line := range lines {
					d.text("", line, nil)
				}
			}
		}
	})
}

// primaryLabel returns the label the server gave the tool call names, or nil when it gave none. A tool_call that carries several calls
// has a label for each of them and none for itself, so it is drawn from its own tool's metadata, never as the first tool it carries.
func primaryLabel(call *sessionsv1.ToolCall) *sessionsv1.ToolLabel {
	for _, label := range call.GetLabels() {
		if label.GetName() == call.GetName() {
			return label
		}
	}
	return nil
}

// callView finds the custom view for a call: the shared view its label or its tool names, or the view registered for the tool itself.
func (c *chat) callView(label *sessionsv1.ToolLabel, tool *toolsv1.Tool, name string) (toolsapp.View, bool) {
	if hint := cmp.Or(label.GetViewHint(), tool.GetDisplay().GetViewHint()); hint != "" {
		if view, ok := c.view(hint); ok {
			return view, true
		}
	}
	return c.view(name)
}

// toolGlyph returns the glyph for the icon the call's label carries, or the one its tool declares.
func toolGlyph(label *sessionsv1.ToolLabel, tool *toolsv1.Tool, look theme.Theme) string {
	if icon := label.GetIcon(); icon != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED {
		return render.ToolIconGlyph(icon, look)
	}
	return render.ToolIconGlyph(tool.GetDisplay().GetIcon(), look)
}

// call renders a tool call header, optional custom view, arguments, result, and scanner findings.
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
	label := primaryLabel(call)
	tool := c.tools[call.GetName()]
	shown := cmp.Or(call.GetShown(), call.GetArguments())
	summary, whole := arguments(shown, tool.GetDisplay().GetSubjectArg())
	// Check whether a shared view is configured by the tool label, display metadata, or tool name.
	view, viewed := c.callView(label, tool, call.GetName())
	made := toolsapp.Call{Arguments: shown, Result: answer.GetText(), Failed: answer.GetFailed(), Ended: !t.busy || e.reply < t.last(),
		Display: answer.GetShown(), Settings: c.desk.shown}
	if viewed && view.Line != nil {
		summary = cmp.Or(view.Line(made), summary)
	}
	if summary == "" {
		summary = label.GetPreview()
	}
	// Sanitize tool names, titles, and argument summaries.
	summary = safe(summary)
	// Indent glyph and title to space.Lead, reserving the mark column for fold indicators.
	name := render.Heading(safe(cmp.Or(label.GetText(), tool.GetTitle(), call.GetName())), look)
	head := toolGlyph(label, tool, look) + " " + name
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
			// Always show failures even in Latest-only views.
			latest, ok := t.latest[newest{reply: e.reply, tool: call.GetName()}]
			latestOnly := label.GetLatestOnly() || tool.GetDisplay().GetLatestOnly() || view.Latest
			if !latestOnly || answer.GetFailed() || ok && latest == (callAt{entry: i, call: k}) {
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
		// Render any prompt-injection findings below the result.
		d.flagged(answer)
	})
}

// markup renders and caches markdown lines, reusing active stream lines for completed messages.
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

// running formats the status line for an in-flight tool call.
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

// view looks up a registered custom tool view by name.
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

// outcome extracts displayable text from a tool result, preferring non-JSON Display text or extracted error text.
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

// failureOf extracts and caches the error sentence from a JSON tool error payload.
func failureOf(text string) string {
	key := readKey{sum: maphash.String(readSeed(), text), size: len(text)}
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

// readKey identifies cached parsed tool text by content hash, size, and subject field.
type readKey struct {
	sum     uint64
	size    int
	subject string
}

// readSeed seeds the content hashes of cached parsed tool text, made on first use.
var readSeed = sync.OnceValue(maphash.MakeSeed)

// readingsKept is the maximum number of cached entries before clearing.
const readingsKept = 4096

// readings is a thread-safe bounded cache keyed by readKey.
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

// argumentSum caches a one-line argument summary and whether more details exist.
type argumentSum struct {
	first string
	more  bool
}

// sumKept caps the length of cached argument summaries.
const sumKept = 512

var (
	failuresRead  readings[string]
	argumentsRead readings[argumentSum]
)

// arguments returns a one-line summary and an optional full-argument formatter.
func arguments(raw, subject string) (string, func(width int, look theme.Theme) []string) {
	whole := func(width int, look theme.Theme) []string { return toolsapp.Arguments(raw, width, look) }
	// Cache parsed summaries across transcript redraws.
	key := readKey{sum: maphash.String(readSeed(), raw), size: len(raw), subject: subject}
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

// summed extracts the subject or first string field from a JSON argument object.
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
	// Truncate multi-line summaries to the first line plus a line count.
	first, rest, cut := strings.Cut(summary, "\n")
	if cut {
		first += " · " + strs.Count(strings.Count(rest, "\n")+1, "more line")
	}
	return first, fields > 1 || cut
}
