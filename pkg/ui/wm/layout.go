package wm

import (
	"math"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// Box is a rectangle measured in whole cells.
type Box struct {
	X int `json:"x"`
	Y int `json:"y"`
	W int `json:"w"`
	H int `json:"h"`
}

func (b Box) contains(x, y int) bool {
	return x >= b.X && x < b.X+b.W && y >= b.Y && y < b.Y+b.H
}

func (b Box) empty() bool { return b.W <= 0 || b.H <= 0 }

// within reports whether any of the boxes holds the point.
func within(boxes []Box, x, y int) bool {
	for _, b := range boxes {
		if b.contains(x, y) {
			return true
		}
	}
	return false
}

// Direction on the stage
type Dir int

const (
	Left Dir = iota
	Right
	Up
	Down
)

// Mode is the tile arrangement in a workspace: a master area beside a stack, or a spiral of splits.
type Mode int

const (
	Master Mode = iota
	Dwindle
)

func (m Mode) String() string {
	if m == Dwindle {
		return "dwindle"
	}
	return "master"
}

// ParseMode returns the mode that s names, and false when s is not a mode name.
func ParseMode(s string) (Mode, bool) {
	switch s {
	case "master":
		return Master, true
	case "dwindle":
		return Dwindle, true
	}
	return Master, false
}

const (
	narrowWidth  = 72
	minRatio     = 0.3
	maxRatio     = 0.8
	defaultRatio = 0.62
	minSplit     = 0.2
	maxSplit     = 0.8
)

// minimums lists the minimum sizes the layout gives a window and an area. minW by minH is the minimum frame: its height is the border, the
// inset and minContentH rows of content, and its width is the larger of two needs, the border, the inset and minContentW columns of
// content, and frameTitleW, the narrowest top edge with room for a title piece. It is the minimum tile, the minimum stack column width,
// the minimum float, and the minimum side of a dwindle cut. masterW and stackW are the minimum widths for the main area and the stack side
// by side: the border, the inset and mainContentW or stackContentW columns of content, and never under minW.
type minimums struct {
	minW, minH      int
	masterW, stackW int
}

// minimumsAt returns the layout's minimum sizes on a terminal with insetX blank columns between a frame's border and its content.
func minimumsAt(insetX int) minimums {
	sides := 2 + 2*insetX
	minW := max(sides+minContentW, frameTitleW)
	return minimums{
		minW:    minW,
		minH:    2 + 2*space.InsetY + minContentH,
		masterW: max(sides+mainContentW, minW),
		stackW:  max(sides+stackContentW, minW),
	}
}

// grid lists the gap that the layout keeps between two windows and the minimum sizes it gives them.
type grid struct {
	gap
	minimums
}

// masterCut returns how the master arrangement cuts a stage w by h between the main area and the stack: side by side or one over the
// other, and the bounds on the main area's size along the cut. Side by side comes first on a wide stage, where both areas keep their
// minimum widths. One over the other comes next, where both keep a minimum frame's height, then side by side with a minimum frame's width
// each on a stage too short to stack them. On a stage too small for either, the main area keeps a minimum frame's height when it can and
// the stack takes the rest.
func masterCut(w, h int, gr grid) (side bool, lo, hi int) {
	switch {
	case w >= narrowWidth && w >= gr.masterW+gr.x+gr.stackW:
		return true, gr.masterW, w - gr.x - gr.stackW
	case h >= 2*gr.minH+gr.y:
		return false, gr.minH, h - gr.y - gr.minH
	case w >= 2*gr.minW+gr.x:
		return true, gr.minW, w - gr.x - gr.minW
	}
	main := max(min(gr.minH, h-gr.y-1), 1)
	return false, main, main
}

// arrange returns the boxes of n tiles in a stage w by h: the first mainCount stacked in the main area and the rest stacked beside or
// below it, every two tiles apart by the gap, and no tile under the minimum frame while the stage has room for that.
func arrange(w, h, n int, ratio float64, weights []float64, gr grid, mainCount int) []Box {
	if n <= 0 || w <= 0 || h <= 0 {
		return nil
	}
	mainCount = min(max(mainCount, 1), n)
	boxes := make([]Box, n)
	if mainCount == n {
		copy(boxes, stackBoxes(Box{0, 0, w, h}, n, weights, gr))
		return boxes
	}
	ratio = clampRatio(ratio)
	var area, stack Box
	if side, lo, hi := masterCut(w, h, gr); side {
		mw := min(max(int(math.Round(float64(w)*ratio)), lo), hi)
		area = Box{0, 0, mw, h}
		stack = Box{mw + gr.x, 0, max(w-mw-gr.x, 0), h}
	} else {
		mh := min(max(int(math.Round(float64(h)*ratio)), lo), hi)
		area = Box{0, 0, w, mh}
		stack = Box{0, mh + gr.y, w, max(h-mh-gr.y, 0)}
	}
	var mw, sw []float64
	if len(weights) == n {
		mw, sw = weights[:mainCount], weights[mainCount:]
	}
	copy(boxes[:mainCount], stackBoxes(area, mainCount, mw, gr))
	copy(boxes[mainCount:], stackBoxes(stack, n-mainCount, sw, gr))
	return boxes
}

// masterRange returns the bounds on the master share that still move the cut between the main area and the stack on a stage w by h: within
// minRatio and maxRatio, and within the minimum sizes masterCut keeps on both sides. A drag and a key stop at those bounds.
func masterRange(w, h int, gr grid) (lo, hi float64) {
	side, least, most := masterCut(w, h, gr)
	size := h
	if side {
		size = w
	}
	size = max(size, 1)
	lo = max(minRatio, float64(least)/float64(size))
	hi = min(maxRatio, float64(most)/float64(size))
	if lo > hi {
		lo, hi = hi, hi
	}
	return lo, hi
}

// stackBoxes returns the boxes of n stack entries inside an area, in columns when rows run short and each column split by weight, every
// two entries apart by the gap. No column is narrower than the minimum frame and no entry shorter than it while the area has room for
// that. An area with more entries than fit at those sizes squeezes the last entries in each column.
func stackBoxes(area Box, n int, weights []float64, gr grid) []Box {
	out := make([]Box, n)
	if n == 0 || area.W <= 0 || area.H <= 0 {
		return out
	}
	perCol := max(1, (area.H+gr.y)/(gr.minH+gr.y))
	cols := (n + perCol - 1) / perCol
	cols = min(cols, max(1, (area.W+gr.x)/(gr.minW+gr.x)))
	cols = max(cols, 1)
	perCol = (n + cols - 1) / cols
	widths := split(area.W, nil, cols, gr.x, gr.minW)
	x := area.X
	for c := 0; c < cols; c++ {
		lo, hi := c*perCol, min((c+1)*perCol, n)
		if lo >= hi {
			break
		}
		var ws []float64
		if len(weights) == n {
			ws = weights[lo:hi]
		}
		heights := split(area.H, ws, hi-lo, gr.y, gr.minH)
		y := area.Y
		for i := lo; i < hi; i++ {
			out[i] = Box{x, y, widths[c], heights[i-lo]}
			y += heights[i-lo] + gr.y
		}
		x += widths[c] + gr.x
	}
	return out
}

// split returns the sizes that share total among n parts by weight with a gap between every two. No part is smaller than floor while the
// total has room for that. A total too small for every part at floor gives the first parts floor, and the parts after them share the rest
// evenly with one cell or more each. A total too small for one cell each leaves the last parts empty.
func split(total int, weights []float64, n, gap, floor int) []int {
	out := make([]int, n)
	if n == 0 {
		return out
	}
	floor = max(floor, 1)
	avail := max(total-gap*(n-1), 0)
	if avail < n {
		for i := range min(avail, n) {
			out[i] = 1
		}
		return out
	}
	if avail < n*floor {
		full := min((avail-n)/(floor-1), n)
		rest := avail - full*floor
		for i := range out {
			if i < full {
				out[i] = floor
				continue
			}
			out[i] = rest / (n - full)
			if i-full < rest%(n-full) {
				out[i]++
			}
		}
		return out
	}
	ws := make([]float64, n)
	for i := range ws {
		ws[i] = 1
		if len(weights) == n && weights[i] > 0 {
			ws[i] = weights[i]
		}
	}
	// A part with a weighted share under floor takes floor, and the others share the rest by weight, until every share reaches floor
	fixed := make([]bool, n)
	rest, sum := avail, 0.0
	for {
		rest, sum = avail, 0
		for i := range ws {
			if fixed[i] {
				rest -= floor
			} else {
				sum += ws[i]
			}
		}
		grew := false
		for i := range ws {
			if !fixed[i] && sum > 0 && float64(rest)*ws[i]/sum < float64(floor) {
				fixed[i], grew = true, true
			}
		}
		if !grew {
			break
		}
	}
	used := 0
	for i := range out {
		out[i] = floor
		if !fixed[i] && sum > 0 {
			out[i] = max(floor, int(math.Floor(float64(rest)*ws[i]/sum)))
		}
		used += out[i]
	}
	for i := n - 1; used > avail && i >= 0; i-- {
		over := min(used-avail, out[i]-floor)
		out[i] -= over
		used -= over
	}
	for i := 0; used < avail; i = (i + 1) % n {
		out[i]++
		used++
	}
	return out
}

func clampRatio(r float64) float64 { return min(max(r, minRatio), maxRatio) }

func clampSplit(r float64) float64 { return min(max(r, minSplit), maxSplit) }

// Box shrunk toward its center by a share of its size, where cards pop in from and out to
func shrunk(b Box, share float64) (x, y, w, h float64) {
	w = float64(b.W) * (1 - share)
	h = float64(b.H) * (1 - share)
	x = float64(b.X) + (float64(b.W)-w)/2
	y = float64(b.Y) + (float64(b.H)-h)/2
	return x, y, w, h
}

// grown returns a box that is a share of the target size, centered on the origin box. A card opened from another card grows out of that
// origin.
func grown(origin, target Box, share float64) (x, y, w, h float64) {
	w = float64(target.W) * share
	h = float64(target.H) * share
	x = float64(origin.X) + (float64(origin.W)-w)/2
	y = float64(origin.Y) + (float64(origin.H)-h)/2
	return x, y, w, h
}

// node is a node in the dwindle split tree: a leaf with a tile, or a cut with two subtrees.
type node struct {
	leaf     *entry
	a, b     *node
	parent   *node
	vertical bool
	ratio    float64
	box      Box
}

// layout assigns the box to the subtree, cutting it between the children by the ratio with the gap between them. Each side of a cut gets
// at least the size its own subtree needs while the box has room for both.
func (n *node) layout(box Box, gr grid) {
	n.box = box
	if n.leaf != nil {
		n.leaf.box = box
		return
	}
	aw, ah := n.a.need(gr)
	bw, bh := n.b.need(gr)
	r := clampSplit(n.ratio)
	if n.vertical {
		a := cutAt(box.W, r, aw, bw, gr.x)
		n.a.layout(Box{box.X, box.Y, a, box.H}, gr)
		n.b.layout(Box{box.X + a + gr.x, box.Y, max(box.W-a-gr.x, 0), box.H}, gr)
		return
	}
	a := cutAt(box.H, r, ah, bh, gr.y)
	n.a.layout(Box{box.X, box.Y, box.W, a}, gr)
	n.b.layout(Box{box.X, box.Y + a + gr.y, box.W, max(box.H-a-gr.y, 0)}, gr)
}

// need returns the minimum box the subtree takes: a minimum frame for a tile, and for a cut its two sides' needs with the gap between them.
func (n *node) need(gr grid) (w, h int) {
	if n == nil || n.leaf != nil {
		return gr.minW, gr.minH
	}
	aw, ah := n.a.need(gr)
	bw, bh := n.b.need(gr)
	if n.vertical {
		return aw + gr.x + bw, max(ah, bh)
	}
	return max(aw, bw), ah + gr.y + bh
}

// cutAt returns the size the first side of a cut takes out of total: its share by the ratio, within the sizes the two sides need with the
// gap between them. A total too small for both needs gives the side the ratio favors its need, and the other side what is left.
func cutAt(total int, r float64, needA, needB, gap int) int {
	room := total - gap
	if room <= 1 {
		return max(min(total, 1), 0)
	}
	if needA+needB <= room {
		return min(max(int(math.Round(float64(total)*r)), needA), room-needB)
	}
	if r >= 0.5 {
		return min(needA, room-1)
	}
	return max(room-needB, 1)
}

// splitRange returns the bounds on the ratio that still move the cut: within minSplit and maxSplit, and within the sizes its two sides
// need. A drag and a key stop at those bounds.
func (n *node) splitRange(gr grid) (lo, hi float64) {
	aw, ah := n.a.need(gr)
	bw, bh := n.b.need(gr)
	total, needA, needB, g := n.box.W, aw, bw, gr.x
	if !n.vertical {
		total, needA, needB, g = n.box.H, ah, bh, gr.y
	}
	size := float64(max(total, 1))
	lo = max(minSplit, float64(needA)/size)
	hi = min(maxSplit, float64(total-g-needB)/size)
	if lo > hi {
		lo, hi = hi, hi
	}
	return lo, hi
}

// leaves appends the subtree tiles to out in reading order and returns the result.
func (n *node) leaves(out []*entry) []*entry {
	if n == nil {
		return out
	}
	if n.leaf != nil {
		return append(out, n.leaf)
	}
	return n.b.leaves(n.a.leaves(out))
}

// Leaf holding the tile
func (n *node) find(e *entry) *node {
	if n == nil {
		return nil
	}
	if n.leaf == e {
		return n
	}
	if f := n.a.find(e); f != nil {
		return f
	}
	return n.b.find(e)
}

// even sets every cut in the subtree back to an even split.
func (n *node) even() {
	if n == nil || n.leaf != nil {
		return
	}
	n.ratio = 0.5
	n.a.even()
	n.b.even()
}

// Cut direction a box takes when a tile is opened over it, side by side only when it is three times wider than tall in cells
func cutOf(b Box) bool {
	return b.empty() || b.W >= 3*b.H
}

// Card placed in a workspace with the motion state of its frame
type entry struct {
	id       int
	card     Card
	ws       *Workspace
	rect     anim.Rect
	open     anim.Value
	lit      anim.Value
	hover    anim.Value
	pulse    anim.Value
	shake    anim.Value
	hide     anim.Value
	urgency  Urgency
	decode   float64
	weight   float64
	floating bool
	box      Box
	fbox     Box
	// fit is the content size used to size a dialog, a floating window or the palette's sheet. A tile keeps it zero because the layout
	// sets a tile's size
	fit     Box
	origin  Box
	placed  bool
	held    bool
	closing bool
	dirty   bool
	dim     float64
	// top is the screen row where the first content row was last drawn
	top    int
	raw    screen
	tinted screen
	view   string
	// Lines of the view as drawn into the rows, whether each draws the same on its own as within the view, and the rows drawn again since
	// the content was last tinted
	drawn   []string
	clean   []int8
	redrawn []int
	hints   []hintSpan
	// buttons lists the button actions that the bottom edge shows, in order
	buttons []string
	// button is the index of the button that enter presses. It is the first button unless tab moved the choice. first is the index of the
	// first button on screen
	button, first int
	// sheets lists the sheets that the card asked to show inside its frame. The first sheet shows, and the others wait behind it
	sheets []*entry
	// host is the entry that shows this sheet in its frame, and of is the card that asked for the sheet, which may be one tab in a group.
	// Both are nil when the entry is not a sheet
	host *entry
	of   Card
	// lineX0 and lineX1 bound the screen columns for the top edge line that fires lineAction on a click. They are zero while lineAction is
	// empty
	lineX0, lineX1 int
	lineAction     string
	// When a sheet came into view and when a key last went past it to its card while it held keys back
	shownAt, lastKey time.Time
	// chrome caches the frame edge drawings between frames
	chrome chrome
	// over scrolls the card's view while it draws more rows than its content box gives it
	over overflow
}

// hintSpan is the stage column range that one bottom edge button or legend entry covers, with the action that it fires.
type hintSpan struct {
	x0, x1 int
	id     string
}

func (e *entry) key() string { return keyOf(e.card) }

// Workspace is a space for cards, tiled in master and stack order, with floating dialogs above the tiles.
type Workspace struct {
	ID     string
	tiles  []*entry
	floats []*entry
	focus  *entry
	zoom   *entry
	ratio  float64
	mode   Mode
	main   int
	tree   *node
	urgent bool
	shift  anim.Value
}

// Tiles the main area holds in the master arrangement
func (w *Workspace) MainCount() int { return max(w.main, 1) }

// Cards in the workspace, tiles first then floats
func (w *Workspace) Cards() []Card {
	out := make([]Card, 0, len(w.tiles)+len(w.floats))
	for _, e := range w.entries() {
		out = append(out, e.card)
	}
	return out
}

func (w *Workspace) entries() []*entry {
	out := make([]*entry, 0, len(w.tiles)+len(w.floats))
	out = append(out, w.tiles...)
	out = append(out, w.floats...)
	return out
}

func (w *Workspace) find(key string) *entry {
	for _, e := range w.entries() {
		if e.closing {
			continue
		}
		if e.key() == key {
			return e
		}
		if g, grouped := e.card.(*Tabs); grouped && g.held(key) != nil {
			return e
		}
	}
	return nil
}

// holds returns the entry with card c, or the entry with a Holder card that has c. It searches the tiles before the floats, in the same
// order as entries. The manager calls it for each working window on every frame, so it searches the two slices in place and does not
// build a list.
func (w *Workspace) holds(c Card) *entry {
	for _, among := range [2][]*entry{w.tiles, w.floats} {
		for _, e := range among {
			if e.card == c {
				return e
			}
			if h, ok := e.card.(Holder); ok && h.Holds(c) {
				return e
			}
		}
	}
	return nil
}

func (w *Workspace) remove(e *entry) {
	w.removeLeaf(e)
	if i := slices.Index(w.tiles, e); i >= 0 {
		w.tiles = slices.Delete(w.tiles, i, i+1)
	}
	if i := slices.Index(w.floats, e); i >= 0 {
		w.floats = slices.Delete(w.floats, i, i+1)
	}
	if w.zoom == e {
		w.zoom = nil
	}
	if w.focus == e {
		w.focus = nil
	}
}

// liveFloats counts the workspace floats that are not closing.
func (w *Workspace) liveFloats() int {
	n := 0
	for _, e := range w.floats {
		if !e.closing {
			n++
		}
	}
	return n
}

// Puts a float on top of the pile
func (w *Workspace) addFloat(e *entry) {
	w.floats = append(w.floats, e)
}

// Raises a float to the top of the pile
func (w *Workspace) raise(e *entry) {
	if i := slices.Index(w.floats, e); i >= 0 {
		w.floats = slices.Delete(w.floats, i, i+1)
		w.addFloat(e)
	}
}

// Trades two tiles while focus stays on the same card
func (w *Workspace) swap(a, b *entry) {
	i, j := slices.Index(w.tiles, a), slices.Index(w.tiles, b)
	if i < 0 || j < 0 || i == j {
		return
	}
	w.tiles[i], w.tiles[j] = w.tiles[j], w.tiles[i]
	na, nb := w.tree.find(a), w.tree.find(b)
	if na != nil && nb != nil {
		na.leaf, nb.leaf = b, a
	}
}

// neighbor returns the tile with the nearest box beyond the edge of e in direction d, or nil when no tile lies that way.
func (w *Workspace) neighbor(e *entry, d Dir) *entry {
	var best *entry
	bestDist := 0
	for _, o := range w.tiles {
		if o == e || o.closing {
			continue
		}
		a, b := e.box, o.box
		var dist int
		switch d {
		case Left:
			if b.X+b.W > a.X || !overlaps(a.Y, a.H, b.Y, b.H) {
				continue
			}
			dist = a.X - (b.X + b.W)
		case Right:
			if b.X < a.X+a.W || !overlaps(a.Y, a.H, b.Y, b.H) {
				continue
			}
			dist = b.X - (a.X + a.W)
		case Up:
			if b.Y+b.H > a.Y || !overlaps(a.X, a.W, b.X, b.W) {
				continue
			}
			dist = a.Y - (b.Y + b.H)
		case Down:
			if b.Y < a.Y+a.H || !overlaps(a.X, a.W, b.X, b.W) {
				continue
			}
			dist = b.Y - (a.Y + a.H)
		}
		if best == nil || dist < bestDist {
			best, bestDist = o, dist
		}
	}
	return best
}

func overlaps(a, aw, b, bw int) bool {
	return a < b+bw && b < a+aw
}

// at returns the window with the stage point inside its frame, the floats first from the top of the pile. A zoomed tile covers the tiles
// behind it, so at returns nil when the point is outside the zoomed frame.
func (w *Workspace) at(x, y int) *entry {
	for i := len(w.floats) - 1; i >= 0; i-- {
		if e := w.floats[i]; !e.closing && e.frame().contains(x, y) {
			return e
		}
	}
	if w.zoom != nil {
		if w.zoom.frame().contains(x, y) {
			return w.zoom
		}
		return nil
	}
	for _, e := range w.tiles {
		if !e.closing && e.frame().contains(x, y) {
			return e
		}
	}
	return nil
}

// frame returns the entry's frame box as painted now, in stage coordinates: where its motion has it, moved sideways by its workspace's
// slide and by its rattle. Painting, the cursor and every hit test take the frame from here, so they agree to the cell.
func (e *entry) frame() Box {
	x, y, w, h := e.rect.Cells()
	x += int(math.Round(e.shake.Pos))
	if e.ws != nil {
		x += int(math.Round(e.ws.shift.Pos))
	}
	return Box{x, y, w, h}
}

// slotAt returns the slot index for the tile with a resting box that contains the stage point, or -1 when no resting box contains it.
func (w *Workspace) slotAt(x, y int) int {
	for i, e := range w.tiles {
		if e.box.contains(x, y) {
			return i
		}
	}
	return -1
}

// live returns the workspace tiles that are not closing.
func (w *Workspace) live() []*entry {
	out := make([]*entry, 0, len(w.tiles))
	for _, e := range w.tiles {
		if !e.closing {
			out = append(out, e)
		}
	}
	return out
}

// addTile adds a tile, cutting the focused tile in the dwindle tree or landing at the top of the master stack.
func (w *Workspace) addTile(e *entry, gr grid) {
	if w.mode == Dwindle {
		at := w.focus
		if at == nil || at.floating || at.closing {
			at = nil
		}
		w.insertLeaf(e, at, gr)
		w.syncTiles()
		return
	}
	at := min(w.MainCount(), len(w.tiles))
	w.tiles = slices.Insert(w.tiles, at, e)
}

// insertLeaf cuts the leaf of at, or the last leaf, in two with e on the right or below. A cut that cannot give both halves a minimum frame
// is refused: the leaf is cut the other way when that fits, and otherwise the largest leaf that fits a cut either way is cut instead. Only
// when no leaf fits a cut is the leaf of at cut anyway, and the halves under the minimum frame show their glyph chips.
func (w *Workspace) insertLeaf(e, at *entry, gr grid) {
	nl := &node{leaf: e, ratio: 0.5}
	if w.tree == nil {
		w.tree = nl
		return
	}
	target := w.tree.find(at)
	if target == nil {
		if last := w.tree.leaves(nil); len(last) > 0 {
			target = w.tree.find(last[len(last)-1])
		}
	}
	if target == nil {
		w.tree = nl
		return
	}
	vertical := cutOf(target.box)
	// A tree not laid out yet, as one restored before the stage has a size, has no boxes to measure
	if !target.box.empty() {
		if v, ok := cutFits(target.box, vertical, gr); ok {
			vertical = v
		} else if roomy, v, ok := w.tree.roomiest(gr); ok {
			target, vertical = roomy, v
		}
	}
	cut := &node{a: target, b: nl, parent: target.parent, vertical: vertical, ratio: 0.5, box: target.box}
	switch {
	case target.parent == nil:
		w.tree = cut
	case target.parent.a == target:
		target.parent.a = cut
	default:
		target.parent.b = cut
	}
	target.parent, nl.parent = cut, cut
}

// removeLeaf drops the leaf for e and moves its sibling subtree up into the parent position.
func (w *Workspace) removeLeaf(e *entry) {
	n := w.tree.find(e)
	if n == nil {
		return
	}
	p := n.parent
	if p == nil {
		w.tree = nil
		return
	}
	sib := p.a
	if sib == n {
		sib = p.b
	}
	sib.parent = p.parent
	switch {
	case p.parent == nil:
		w.tree = sib
	case p.parent.a == p:
		p.parent.a = sib
	default:
		p.parent.b = sib
	}
}

// Flips the cut that holds the tile, reporting whether there was one
func (w *Workspace) flipSplit(e *entry) bool {
	n := w.tree.find(e)
	if n == nil || n.parent == nil {
		return false
	}
	n.parent.vertical = !n.parent.vertical
	return true
}

// splitFor returns the cut with a boundary on the given edge of the tile, or nil when that edge is the stage edge.
func (w *Workspace) splitFor(e *entry, reg region) *node {
	cur := w.tree.find(e)
	if cur == nil {
		return nil
	}
	for p := cur.parent; p != nil; cur, p = p, p.parent {
		switch reg {
		case rRight:
			if p.vertical && p.a == cur {
				return p
			}
		case rLeft:
			if p.vertical && p.b == cur {
				return p
			}
		case rBottom:
			if !p.vertical && p.a == cur {
				return p
			}
		}
	}
	return nil
}

// cutFits returns the direction to cut a box in two so that both halves hold a minimum frame: the preferred direction when it fits, or the
// other one when only that fits, and false when neither fits.
func cutFits(b Box, vertical bool, gr grid) (bool, bool) {
	fits := func(v bool) bool {
		if v {
			return b.W >= 2*gr.minW+gr.x && b.H >= gr.minH
		}
		return b.H >= 2*gr.minH+gr.y && b.W >= gr.minW
	}
	switch {
	case fits(vertical):
		return vertical, true
	case fits(!vertical):
		return !vertical, true
	}
	return vertical, false
}

// roomiest returns the leaf with the largest box among those that fit a cut into two minimum frames, with the direction to cut it, and
// false when no leaf fits one.
func (n *node) roomiest(gr grid) (*node, bool, bool) {
	var best *node
	vertical, area := false, -1
	for _, e := range n.leaves(nil) {
		leaf := n.find(e)
		v, ok := cutFits(leaf.box, cutOf(leaf.box), gr)
		if ok && leaf.box.W*leaf.box.H > area {
			best, vertical, area = leaf, v, leaf.box.W*leaf.box.H
		}
	}
	return best, vertical, best != nil
}

// rebuildTree rebuilds the tree from the tile order as a spiral laid out in the stage box.
func (w *Workspace) rebuildTree(stage Box, gr grid) {
	w.tree = nil
	var prev *entry
	for _, e := range w.live() {
		w.insertLeaf(e, prev, gr)
		w.tree.layout(stage, gr)
		prev = e
	}
}

// syncTiles orders the tiles in tree reading order and puts closing cards last.
func (w *Workspace) syncTiles() {
	out := w.tree.leaves(nil)
	for _, e := range w.tiles {
		if e.closing {
			out = append(out, e)
		}
	}
	w.tiles = out
}
