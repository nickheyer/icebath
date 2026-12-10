package tty

import "slices"

// want pairs a target Cell with its selected output encoding and provisional blind flag.
type want struct {
	Cell
	enc   enc
	blind bool
}

// chunk is a contiguous run of target columns sharing dirtiness, style, link, and encoding.
type chunk struct {
	a, b  int
	dirty bool
	blank bool
	style Style
	link  uint32
	enc   enc
	blind bool
}

// Action kinds within a rowPlan.
const (
	actSkip = iota
	actPrint
	actErase
	actClear
)

// action is one step in a rowPlan.
type action struct {
	kind  int
	chunk int
	pen   Style
}

// rowState tracks terminal state and accumulated cost during row-plan DP.
type rowState struct {
	cur    cursor
	pen    Style
	link   uint32
	penok  bool
	dec    bool
	decok  bool
	cost   int
	parent int
	act    action
	done   bool
}

// rowPlan stores the optimal action sequence and exit state for updating a row.
type rowPlan struct {
	acts  []action
	cost  int
	entry cursor
	epen  Style
	elink uint32
	lead  int
	exit  rowState
}

// planner computes minimal scroll regions and per-row paint plans.
type planner struct {
	dirty  []bool
	chunks []chunk
	states [][]rowState
	rep    bool
	// Row-hashing scratch buffers for vertical scroll planning.
	thashes []uint64
	thashed []bool
	differ  []int
	byHash  map[uint64][]int
	scratch []Cell
}

// markDirty marks columns in row y that differ from tgt, expanding across overlapped wide clusters.
func (pl *planner) markDirty(s *screen, y int, row []want) bool {
	w := s.w
	pl.dirty = slices.Grow(pl.dirty[:0], w)[:w]
	d := pl.dirty
	mrow, known := s.row(y), s.rowKnown(y)
	any := false
	for x := 0; x < w; x++ {
		d[x] = !known[x] || row[x].blind || !sameCell(&mrow[x], &row[x].Cell)
		any = any || d[x]
	}
	if !any {
		return false
	}
	for changed := true; changed; {
		changed = false
		for x := 0; x < w; x++ {
			if !d[x] {
				continue
			}
			for side := 0; side < 2; side++ {
				a, b := 0, 0
				if side == 0 {
					a, b = wantSpan(row, x)
				} else {
					a, b = cellSpan(mrow, x)
				}
				for i := a; i < b; i++ {
					if !d[i] {
						d[i], changed = true, true
					}
				}
			}
		}
	}
	return true
}

// wantSpan returns the column range [a, b) occupied by the target cluster at x.
func wantSpan(row []want, x int) (int, int) {
	a := x
	for a > 0 && row[a].Width == 0 {
		a--
	}
	return a, min(a+max(int(row[a].Width), 1), len(row))
}

// cellSpan returns the column range [a, b) occupied by the screen cluster at x.
func cellSpan(row []Cell, x int) (int, int) {
	a := x
	for a > 0 && row[a].Width == 0 {
		a--
	}
	return a, min(a+max(int(row[a].Width), 1), len(row))
}

// chunk partitions row into runs of uniform dirtiness, style, link, and encoding.
func (pl *planner) chunk(row []want) {
	pl.chunks = pl.chunks[:0]
	w := len(row)
	for x := 0; x < w; {
		c := &row[x]
		n := max(int(c.Width), 1)
		blank := c.Text == " " && c.Style == Style{Bg: c.Style.Bg} && c.Rider == "" && c.After == ""
		k := chunk{a: x, b: min(x+n, w), dirty: pl.dirty[x], blank: blank, style: c.Style, link: c.Link, enc: c.enc, blind: c.blind}
		if last := len(pl.chunks) - 1; last >= 0 {
			p := &pl.chunks[last]
			if p.dirty == k.dirty && p.blank == k.blank && p.style == k.style && p.link == k.link && p.enc == k.enc && !p.blind && !k.blind {
				p.b = k.b
				x += n
				continue
			}
		}
		pl.chunks = append(pl.chunks, k)
		x += n
	}
}

// runs iterates over repeat runs of identical repeatable cells inside chunk k.
func (pl *planner) runs(row []want, k chunk, f func(x, n int)) {
	for x := k.a; x < k.b; {
		c := &row[x]
		n := 1
		if pl.rep && k.enc == encText && repeatable(c) {
			for x+n < k.b && row[x+n].Text == c.Text && repeatable(&row[x+n]) {
				n++
			}
		}
		f(x, n)
		x += max(int(c.Width), 1) * n
	}
}

// repeatable reports whether c is a single-rune, single-column cell eligible for REP.
func repeatable(c *want) bool {
	return c.Width == 1 && c.Rider == "" && c.After == "" && !c.blind && len(c.Text) <= 4 && len([]rune(c.Text)) == 1
}

// clusterCost estimates the byte cost of printing c in its encoding.
func clusterCost(c *want) int {
	n := len(c.Rider) + len(c.After)
	if c.enc == encText && c.Width > 0 && fragile(c.Text) {
		n += 5
	}
	switch c.enc {
	case encDEC:
		return n + 1
	case encSized:
		return n + 9 + digits(int(c.Width)) + len(c.Text)
	}
	return n + len(c.Text)
}

// printCost estimates the byte cost of printing chunk k, accounting for REP.
func (pl *planner) printCost(row []want, k chunk) int {
	total := 0
	pl.runs(row, k, func(x, n int) {
		one := clusterCost(&row[x])
		if n == 1 {
			total += one
			return
		}
		total += min(one*n, one+len(csiN('b', n-1)))
	})
	return total
}

// planRow finds the minimum-cost action sequence for row y starting from in.
func (pl *planner) planRow(s *screen, y int, row []want, in rowState) (rowPlan, bool) {
	if !pl.markDirty(s, y, row) {
		return rowPlan{}, false
	}
	pl.chunk(row)
	n := len(pl.chunks)
	for len(pl.states) < n+1 {
		pl.states = append(pl.states, nil)
	}
	for i := 0; i <= n; i++ {
		pl.states[i] = pl.states[i][:0]
	}
	in.cost, in.parent, in.done = 0, -1, false
	pl.states[0] = append(pl.states[0], in)
	best := -1
	var final []rowState
	add := func(i int, st rowState) {
		if st.done {
			final = append(final, st)
			return
		}
		list := pl.states[i]
		for j := range list {
			o := &list[j]
			if o.cur == st.cur && o.pen == st.pen && o.link == st.link && o.penok == st.penok && o.dec == st.dec && o.decok == st.decok {
				if st.cost < o.cost {
					*o = st
				}
				return
			}
		}
		pl.states[i] = append(list, st)
	}
	for i := 0; i < n; i++ {
		pl.prune(i, s.h, s.links)
		for si := range pl.states[i] {
			pl.ways(s, y, row, i, si, pl.states[i][si], func(st rowState) { add(i+1, st) })
		}
	}
	final = append(final, pl.states[n]...)
	for i := range final {
		if best < 0 || final[i].cost < final[best].cost {
			best = i
		}
	}
	end := final[best]
	plan := rowPlan{cost: end.cost, exit: end}
	for st, i := end, n; st.parent >= 0; {
		if st.act.kind != actSkip {
			plan.acts = append(plan.acts, st.act)
		}
		i = st.act.chunk
		st = pl.states[i][st.parent]
	}
	slices.Reverse(plan.acts)
	if len(plan.acts) > 0 {
		first := pl.chunks[plan.acts[0].chunk]
		plan.entry = cursor{x: first.a, y: y, xok: true, yok: true}
		plan.epen, plan.elink = plan.acts[0].pen, first.link
		if plan.acts[0].kind != actPrint {
			plan.elink = 0
		}
		plan.lead = motionCost(in.cur, first.a, y, s.h) + penCostFrom(in, plan.epen, plan.elink, s.links)
	}
	return plan, true
}

// ways enumerates valid transitions (skip, print, erase, clear) from st across chunk i.
func (pl *planner) ways(s *screen, y int, row []want, i, si int, st rowState, add func(rowState)) {
	k := pl.chunks[i]
	step := func(kind int, pen Style, link uint32, extra int, cur cursor, done bool, dec bool) {
		nx := st
		nx.parent, nx.act, nx.done = si, action{kind: kind, chunk: i, pen: pen}, done
		nx.cost += extra
		if kind != actSkip {
			m := motionCost(st.cur, k.a, y, s.h)
			p := penCostFrom(st, pen, link, s.links)
			nx.cost += m + p
			nx.pen, nx.link, nx.penok = pen, link, true
		}
		if kind == actPrint {
			if !st.decok || st.dec != dec {
				nx.cost += 3
			}
			nx.dec, nx.decok = dec, true
		}
		nx.cur = cur
		add(nx)
	}
	if !k.dirty {
		step(actSkip, st.pen, st.link, 0, st.cur, false, st.dec)
	}
	if k.dirty || (!k.blind && !s.pixels) {
		end := cursor{x: k.b, y: y, xok: k.b < s.w && !k.blind, yok: true}
		step(actPrint, k.style, k.link, pl.printCost(row, k), end, false, k.enc == encDEC)
	}
	if k.dirty && k.blank && k.link == 0 {
		blank := Style{Bg: k.style.Bg}
		at := cursor{x: k.a, y: y, xok: true, yok: true}
		step(actErase, blank, 0, len(csiN('X', k.b-k.a)), at, false, st.dec)
		if pl.clearable(i) {
			step(actClear, blank, 0, 3, at, true, st.dec)
		}
	}
}

// prune discards dominated DP states at boundary i when their cost exceeds the cheapest state
// plus the upper-bound transition cost from that state.
func (pl *planner) prune(i, h int, links *linkTable) {
	list := pl.states[i]
	if len(list) < 2 {
		return
	}
	least := 0
	for j := range list {
		if list[j].cost < list[least].cost {
			least = j
		}
	}
	cheapest := list[least]
	kept := list[:0]
	for j, st := range list {
		if j == least || st.cost < cheapest.cost+reach(cheapest, st, h, links) {
			kept = append(kept, st)
		}
	}
	pl.states[i] = kept
}

// reach returns an upper bound in bytes for transitioning terminal state from from to to.
func reach(from, to rowState, h int, links *linkTable) int {
	n := 0
	switch {
	case !to.cur.yok:
	case to.cur.xok:
		n += motionCost(from.cur, to.cur.x, to.cur.y, h)
	case !from.cur.yok || from.cur.y != to.cur.y:
		n += motionCost(from.cur, 0, to.cur.y, h)
	}
	if to.penok {
		n += penCostFrom(from, to.pen, to.link, links)
	}
	if to.decok && (!from.decok || from.dec != to.dec) {
		n += 3
	}
	return n
}

// clearable reports whether EL from chunk i onward can satisfy all remaining dirty blank chunks.
func (pl *planner) clearable(i int) bool {
	bg := pl.chunks[i].style.Bg
	for _, k := range pl.chunks[i:] {
		if !k.dirty || !k.blank || k.link != 0 || k.style.Bg != bg {
			return false
		}
	}
	return true
}

// penCostFrom returns the byte cost of transitioning pen and link to the target values.
func penCostFrom(st rowState, pen Style, link uint32, links *linkTable) int {
	n := 0
	if !st.penok || st.pen != pen {
		n += sgrCost(st.pen, st.penok, pen)
	}
	if !st.penok || st.link != link {
		k := links.list[link]
		n += 6 + len(k.params) + len(k.url)
	}
	return n
}

// stateOf snapshots the current screen cursor, pen, and charset state.
func stateOf(s *screen) rowState {
	return rowState{cur: s.cursor(), pen: s.pen, link: s.link, penok: s.penok, dec: s.dec, decok: s.decok}
}

// emitRow executes plan on s for row y.
func (pl *planner) emitRow(s *screen, y int, row []want, plan rowPlan) {
	for _, a := range plan.acts {
		k := pl.chunks[a.chunk]
		s.moveTo(k.a, y)
		switch a.kind {
		case actPrint:
			s.setPen(a.pen, k.link)
			pl.runs(row, k, func(x, n int) {
				c := row[x]
				s.moveTo(x, y)
				if c.blind {
					s.printBlind(c.Cell)
					return
				}
				one := clusterCost(&c)
				if n > 1 && one+len(csiN('b', n-1)) < one*n {
					s.print(c.Cell, c.enc)
					s.repeat(n - 1)
					return
				}
				for i := 0; i < n; i++ {
					at := x + i*max(int(c.Width), 1)
					s.moveTo(at, y)
					s.print(row[at].Cell, row[at].enc)
					if row[at].enc == encText && fragile(row[at].Text) {
						s.xok = false
					}
				}
			})
		case actErase:
			s.setPen(a.pen, 0)
			s.eraseChars(k.b - k.a)
		case actClear:
			s.setPen(a.pen, 0)
			s.eraseLine()
		}
	}
}
