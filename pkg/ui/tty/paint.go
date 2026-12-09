package tty

import "slices"

// tourExact is the maximum number of row jobs that tour orders by exact search. A frame with more jobs keeps top to bottom order.
const tourExact = 8

// job is a row that the frame repaints. plan is the row plan, which includes its cost.
type job struct {
	y    int
	plan rowPlan
}

// Picture is an image the terminal draws by screen position over a rectangle of cells that the frame keeps blank for it. The renderer
// draws it with the frame that shows it, in the same write: the pictures that go are taken down before anything else, the rows under a
// picture that stays are never scrolled unless it is cheap to draw again, and each picture is drawn once the cells under it are written.
// So no frame reaches the terminal with a picture away from its cells.
type Picture struct {
	// X and Y are the picture's top left cell, W and H the cells it covers.
	X, Y, W, H int
	// ID identifies a picture. A picture with the same ID and cells as a drawn picture shows the same pixels, so it is not drawn again.
	ID uint64
	// Cheap marks a picture that costs a few bytes to draw again, such as a kitty placement for a stored image. The rows under a cheap
	// picture may be scrolled, and the picture is drawn again after the scroll. The rows under any other picture are never scrolled.
	Cheap bool
	// Feeds marks a picture that may move the cursor to the row under it when drawn. On the last row, that move scrolls the screen, so a
	// picture that feeds is never drawn on the last row.
	Feeds bool
	// Draw appends the bytes that draw the picture with the cursor at its top left cell. Erase appends the bytes that take it down. Erase is
	// nil when the cells written over the picture cut it, such as sixel and iTerm2 images, and the renderer erases its cells instead.
	Draw, Erase func([]byte) []byte
}

// Pictures lists the pictures that a view places by screen position, and the kitty cell colors that replace the frame colors.
type Pictures struct {
	Placed []Picture
	// Swaps maps the first frame's color to the shown frame's color for each picture in kitty cells. Kitty cells identify their image by their
	// color, so a picture in kitty cells moves to another frame while the composed frame's cells stay the same.
	Swaps map[Color]Color
}

// pictureWork is what one frame does with the pictures placed by position: the pictures it shows, which of them it draws, the drawn
// pictures it takes down, the rows it may not scroll and the rows it scrolls only by the margins.
type pictureWork struct {
	want  []Picture
	fresh []bool
	down  []Picture
	// pinned marks the rows under a picture that stays and is not cheap, which no scroll moves. guard marks the rows under every picture
	// that stays, which a scroll by deleted and inserted lines would move below the region it scrolls.
	pinned, guard []bool
}

// plan works out the frame's pictures on a screen w by h. It keeps the given pictures that fit on the screen, and sorts the drawn
// pictures into pictures the frame keeps in place and pictures it takes down.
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

// sameCells reports whether two pictures cover the same cells.
func (p Picture) sameCells(o Picture) bool {
	return p.X == o.X && p.Y == o.Y && p.W == o.W && p.H == o.H
}

// covers reports whether the frame draws a picture that is not cheap on the same cells as d, which covers d in full.
func (pw *pictureWork) covers(d Picture) bool {
	for _, p := range pw.want {
		if !p.Cheap && p.sameCells(d) {
			return true
		}
	}
	return false
}

// busy reports whether the frame takes a picture down or draws one.
func (pw *pictureWork) busy() bool { return len(pw.down) > 0 || slices.Contains(pw.fresh, true) }

// drawing reports whether the frame draws a picture.
func (pw *pictureWork) drawing() bool { return slices.Contains(pw.fresh, true) }

// takeDown takes down each picture that the terminal shows and the frame does not show in the same place. For a picture with Erase, such
// as a kitty placement, it appends the Erase bytes. For any other picture, such as a sixel or iTerm2 image, it erases the cells under the
// picture, unless the frame draws a picture that is not cheap over the same cells. Before it erases cells, takeDown writes the full
// default pen, because the cursor save may set another pen before these bytes. It reports whether it set the pen.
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

// scrolled takes down every cheap picture that stays on rows a scroll region moves, and draws it again once the cells are written. The
// scroll by deleted and inserted lines is used only where no picture lies below its region, so only the region moves.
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

// damaged draws again every picture that stays but has a cell the frame writes. The planner writes only the cells that differ on the
// terminal from the target, and a written cell cuts a sixel or iTerm2 image, and in some terminals a kitty image.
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

// draw draws the pictures the frame shows that the terminal does not show where they are, once the cells under them are written. Once a
// picture is drawn, the cursor is unknown and no clean cell is printed over again.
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

// paint brings the terminal to the target, and its pictures to the frame's pictures: the pictures that go are taken down, the rows are
// scrolled around the pictures that stay, the rows are written in the cheapest order and the pictures are drawn, all inside DECSC and
// DECRC when saving.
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
		// When takeDown set the pen, its bytes follow the prefix, so the model pen already matches the terminal pen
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

// usesPen reports whether any row plan writes with pen, which makes pen worth keeping as the saved pen.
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

// hop returns the byte cost of a move from the given state into a row plan, plus the bytes that the plan writes.
func (pl *planner) hop(s *screen, from rowState, to rowPlan) int {
	return motionCost(from.cur, to.entry.x, to.entry.y, s.h) + penCostFrom(from, to.epen, to.elink, s.links) + to.cost - to.lead
}

// tour returns the job order with the fewest motion and pen bytes, found by Held-Karp search for up to tourExact jobs. The cost includes
// the final move to end when end has a known position. With more jobs, tour keeps top to bottom order.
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
