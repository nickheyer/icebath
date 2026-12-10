package tty

import "slices"

// tourExact caps the number of row jobs ordered via exact Held-Karp search.
const tourExact = 8

// job pairs a dirty row index with its planned row operations.
type job struct {
	y    int
	plan rowPlan
}

// Picture represents a screen-positioned terminal image drawn over blank frame cells.
// Images are erased before scrolling/painting and drawn after underlying cells finish updating.
type Picture struct {
	// X, Y, W, H define the cell rectangle covered by the picture.
	X, Y, W, H int
	// ID identifies a picture; unchanged ID and bounds skip redrawing.
	ID uint64
	// Cheap marks placements that are inexpensive to redraw after scrolling (such as kitty placements).
	Cheap bool
	// Feeds marks images that advance the cursor below their bottom edge, preventing placement on the last row.
	Feeds bool
	// Draw and Erase append terminal sequences to draw or remove the picture (Erase may be nil for cell-overwritten protocols).
	Draw, Erase func([]byte) []byte
}

// Pictures stores screen-positioned images and kitty color swaps for a frame.
type Pictures struct {
	Placed []Picture
	// Swaps maps original kitty cell colors to replacement colors for frame updates.
	Swaps map[Color]Color
}

// pictureWork tracks per-frame picture lifecycle: kept, drawn, erased, and scroll-pinned rows.
type pictureWork struct {
	want  []Picture
	fresh []bool
	down  []Picture
	// pinned marks rows under non-cheap images (excluded from scrolling); guard marks rows under all kept images.
	pinned, guard []bool
}

// plan partitions handed and drawn pictures into kept, new, and removed sets on a w x h screen.
func (pw *pictureWork) plan(handed, drawn []Picture, w, h int) {
	pw.want, pw.down = pw.want[:0], pw.down[:0]
	for _, p := range handed {
		if p.Draw == nil || p.W <= 0 || p.H <= 0 || p.X < 0 || p.Y < 0 || p.X+p.W > w || p.Y+p.H > h || p.Feeds && p.Y+p.H >= h {
			continue
		}
		pw.want = append(pw.want, p)
	}
	pw.fresh = slices.Grow(pw.fresh[:0], len(pw.want))[:len(pw.want)]
	for i := range pw.fresh {
		pw.fresh[i] = true
	}
	pw.pinned = slices.Grow(pw.pinned[:0], h)[:h]
	pw.guard = slices.Grow(pw.guard[:0], h)[:h]
	clear(pw.pinned)
	clear(pw.guard)
	for _, d := range drawn {
		i := 0
		for i < len(pw.want) && !(pw.fresh[i] && pw.want[i].ID == d.ID && pw.want[i].sameCells(d)) {
			i++
		}
		if i == len(pw.want) {
			pw.down = append(pw.down, d)
			continue
		}
		pw.fresh[i] = false
		for y := d.Y; y < d.Y+d.H; y++ {
			pw.guard[y] = true
			pw.pinned[y] = pw.pinned[y] || !d.Cheap
		}
	}
}

// sameCells reports whether two pictures occupy the same cell rectangle.
func (p Picture) sameCells(o Picture) bool {
	return p.X == o.X && p.Y == o.Y && p.W == o.W && p.H == o.H
}

// covers reports whether an incoming non-cheap picture completely covers d.
func (pw *pictureWork) covers(d Picture) bool {
	for _, p := range pw.want {
		if !p.Cheap && p.sameCells(d) {
			return true
		}
	}
	return false
}

// busy reports whether any picture must be erased or drawn.
func (pw *pictureWork) busy() bool { return len(pw.down) > 0 || slices.Contains(pw.fresh, true) }

// drawing reports whether any new picture must be drawn.
func (pw *pictureWork) drawing() bool { return slices.Contains(pw.fresh, true) }

// takeDown removes obsolete pictures using Erase if present, or by erasing underlying cells
// unless an incoming non-cheap picture covers them. It resets the pen before erasing cells.
func (pw *pictureWork) takeDown(s *screen) bool {
	penned := false
	for _, d := range pw.down {
		if d.Erase != nil {
			s.out = d.Erase(s.out)
			continue
		}
		if pw.covers(d) || d.X < 0 || d.X >= s.w {
			continue
		}
		if !penned {
			s.penok = false
			s.setPen(Style{}, 0)
			penned = true
		}
		for y := max(d.Y, 0); y < min(d.Y+d.H, s.h); y++ {
			s.moveTo(d.X, y)
			s.eraseChars(min(d.W, s.w-d.X))
		}
	}
	return penned
}

// scrolled erases and schedules redraw for cheap pictures intersecting scrolled regions.
func (pw *pictureWork) scrolled(s *screen, regions []region) {
	for i, p := range pw.want {
		if pw.fresh[i] || !p.Cheap {
			continue
		}
		for _, g := range regions {
			if p.Y <= g.bot && p.Y+p.H-1 >= g.top {
				if p.Erase != nil {
					s.out = p.Erase(s.out)
				}
				pw.fresh[i] = true
				break
			}
		}
	}
}

// damaged schedules redraw for retained pictures with underlying cells about to be overwritten.
func (pw *pictureWork) damaged(s *screen, tgt []want) {
	for i, p := range pw.want {
		if pw.fresh[i] {
			continue
		}
	rows:
		for y := p.Y; y < p.Y+p.H; y++ {
			cells, known := s.row(y), s.rowKnown(y)
			for x := p.X; x < p.X+p.W; x++ {
				if t := &tgt[y*s.w+x]; !known[x] || t.blind || !sameCell(&cells[x], &t.Cell) {
					pw.fresh[i] = true
					break rows
				}
			}
		}
	}
}

// draw emits Draw sequences for new or damaged pictures and invalidates cursor state.
func (pw *pictureWork) draw(s *screen) {
	for i, p := range pw.want {
		if !pw.fresh[i] {
			continue
		}
		s.moveTo(p.X, p.Y)
		s.out = p.Draw(s.out)
		s.xok, s.yok = false, false
		s.pixels = true
	}
}

// paint synchronizes screen cells and pictures with tgt using optimal scroll and row-paint ordering.
func (pl *planner) paint(s *screen, tgt []want, end cursor, save bool, pw *pictureWork) {
	mark := len(s.out)
	rest := stateOf(s)
	penned := pw.takeDown(s)
	regions := pl.scrollPlan(s, tgt, pw.pinned)
	pw.scrolled(s, regions)
	pl.emitScroll(s, regions, pw.guard)
	pw.damaged(s, tgt)
	start := stateOf(s)
	var jobs []job
	for y := 0; y < s.h; y++ {
		if plan, ok := pl.planRow(s, y, tgt[y*s.w:(y+1)*s.w], start); ok && len(plan.acts) > 0 {
			jobs = append(jobs, job{y, plan})
		}
	}
	if save && len(jobs) == 0 && len(s.out) == mark && !pw.drawing() {
		return
	}
	if save {
		end = cursor{}
	}
	order := pl.tour(s, jobs, start, end)
	if save {
		pen := rest.pen
		if len(jobs) > 0 && !(rest.penok && usesPen(jobs, rest.pen)) {
			pen = jobs[order[0]].plan.epen
		}
		var prefix []byte
		if !rest.penok || rest.pen != pen {
			prefix = appendSGR(prefix, rest.pen, rest.penok, pen)
		}
		if !rest.penok || rest.link != 0 {
			prefix = s.links.appendOSC8(prefix, 0)
		}
		prefix = append(prefix, "\x1b7"...)
		s.out = append(s.out[:mark], append(prefix, s.out[mark:]...)...)
		// Skip resetting model pen if takeDown already reset it.
		if !penned {
			s.pen, s.link, s.penok = pen, 0, true
		}
		rest.pen, rest.link, rest.penok = pen, 0, true
	}
	for _, i := range order {
		y := jobs[i].y
		row := tgt[y*s.w : (y+1)*s.w]
		if plan, ok := pl.planRow(s, y, row, stateOf(s)); ok {
			pl.emitRow(s, y, row, plan)
		}
	}
	pw.draw(s)
	if save {
		if s.link != 0 {
			s.setPen(s.pen, 0)
		}
		s.raw("\x1b8")
		s.cx, s.cy, s.xok, s.yok = rest.cur.x, rest.cur.y, rest.cur.xok, rest.cur.yok
		s.pen, s.link, s.penok = rest.pen, 0, true
		s.dec, s.decok = rest.dec, rest.decok
	}
}

// usesPen reports whether any planned row action uses pen.
func usesPen(jobs []job, pen Style) bool {
	for _, j := range jobs {
		for _, a := range j.plan.acts {
			if a.pen == pen {
				return true
			}
		}
	}
	return false
}

// hop computes the transition cost from rowState into rowPlan plus the plan's execution cost.
func (pl *planner) hop(s *screen, from rowState, to rowPlan) int {
	return motionCost(from.cur, to.entry.x, to.entry.y, s.h) + penCostFrom(from, to.epen, to.elink, s.links) + to.cost - to.lead
}

// tour computes an optimal row-visit order via Held-Karp DP for up to tourExact jobs,
// or preserves top-to-bottom order for larger updates.
func (pl *planner) tour(s *screen, jobs []job, start rowState, end cursor) []int {
	n := len(jobs)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	if n <= 1 || n > tourExact {
		return order
	}
	full := 1<<n - 1
	inf := int(^uint(0) >> 2)
	dp := make([]int, (full+1)*n)
	parent := make([]int8, (full+1)*n)
	for i := range dp {
		dp[i] = inf
	}
	for i := range jobs {
		dp[(1<<i)*n+i] = pl.hop(s, start, jobs[i].plan)
		parent[(1<<i)*n+i] = -1
	}
	for mask := 1; mask <= full; mask++ {
		for last := 0; last < n; last++ {
			cur := dp[mask*n+last]
			if cur == inf || mask&(1<<last) == 0 {
				continue
			}
			for next := 0; next < n; next++ {
				if mask&(1<<next) != 0 {
					continue
				}
				m := mask | 1<<next
				c := cur + pl.hop(s, jobs[last].plan.exit, jobs[next].plan)
				if c < dp[m*n+next] {
					dp[m*n+next] = c
					parent[m*n+next] = int8(last)
				}
			}
		}
	}
	best, bestCost := 0, inf
	for last := 0; last < n; last++ {
		c := dp[full*n+last]
		if c == inf {
			continue
		}
		if end.xok {
			c += motionCost(jobs[last].plan.exit.cur, end.x, end.y, s.h)
		}
		if c < bestCost {
			best, bestCost = last, c
		}
	}
	mask := full
	for i := n - 1; i >= 0; i-- {
		order[i] = best
		p := int(parent[mask*n+best])
		mask &^= 1 << best
		best = p
	}
	return order
}
