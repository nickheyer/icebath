package wm

import (
	"math"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/ui/anim"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// Box is a cell-aligned rectangle.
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

// within reports whether (x, y) lies inside any box in boxes.
func within(boxes []Box, x, y int) bool {
	for _, b := range boxes {
		if b.contains(x, y) {
			return true
		}
	}
	return false
}

// Dir is a cardinal direction on the stage.
type Dir int

const (
	Left Dir = iota
	Right
	Up
	Down
)

// Mode selects the tiling algorithm: Master/stack or Dwindle binary splits.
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

// ParseMode parses a layout mode string ("master" or "dwindle").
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

// minimums stores minimum frame dimensions (minW/minH) and side-by-side master/stack widths (masterW/stackW).
type minimums struct {
	minW, minH      int
	masterW, stackW int
}

// minimumsAt computes minimum layout dimensions for a frame with horizontal padding insetX.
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

// grid combines inter-window gaps with minimum frame dimensions.
type grid struct {
	gap
	minimums
}

// masterCut chooses side-by-side or stacked master/stack split and returns the valid master size bounds [lo, hi].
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

// arrange computes layout boxes for n tiles in a w-by-h stage using masterCount, ratio, and tile weights.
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

// masterRange returns the valid [lo, hi] ratio bounds for the master area on a w-by-h stage.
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
		lo = hi
	}
	return lo, hi
}

// stackBoxes packs n tiles into columns inside area, respecting weights, gaps, and minimum frame sizes.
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

// split divides total across n weighted parts separated by gap, clamping each part to at least floor when space permits.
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
	// Pin parts below floor to floor and redistribute remaining space proportionally.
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

// shrunk returns b scaled down around its center by share for pop-in/out animations.
func shrunk(b Box, share float64) (x, y, w, h float64) {
	w = float64(b.W) * (1 - share)
	h = float64(b.H) * (1 - share)
	x = float64(b.X) + (float64(b.W)-w)/2
	y = float64(b.Y) + (float64(b.H)-h)/2
	return x, y, w, h
}

// grown returns a box sized to share of target and centered on origin.
func grown(origin, target Box, share float64) (x, y, w, h float64) {
	w = float64(target.W) * share
	h = float64(target.H) * share
	x = float64(origin.X) + (float64(origin.W)-w)/2
	y = float64(origin.Y) + (float64(origin.H)-h)/2
	return x, y, w, h
}

// node is a binary split-tree node: either a leaf holding a tile or an internal split.
type node struct {
	leaf     *entry
	a, b     *node
	parent   *node
	vertical bool
	ratio    float64
	box      Box
}

// layout recursively assigns boxes to subtrees by ratio while honoring each subtree's minimum size.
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

// need returns the minimum width and height required by this subtree.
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

// cutAt computes the first child's size from total, ratio r, subtree minimums, and gap.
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

// splitRange returns the valid [lo, hi] ratio bounds for node n given its subtrees' minimum sizes.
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
		lo = hi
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

// find returns the leaf node for e, or nil.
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

// even resets all split ratios in the subtree to 0.5.
func (n *node) even() {
	if n == nil || n.leaf != nil {
		return
	}
	n.ratio = 0.5
	n.a.even()
	n.b.even()
}

// cutOf returns true for a vertical split when b is at least three times wider than tall.
func cutOf(b Box) bool {
	return b.empty() || b.W >= 3*b.H
}

// entry pairs a Card with its layout, animation, render cache, and sheet state.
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
	// fit stores the requested content size for overlays and floats; zero for tiled windows.
	fit     Box
	origin  Box
	placed  bool
	held    bool
	closing bool
	dirty   bool
	dim     float64
	// top is the screen row of the first content line from the last render.
	top    int
	raw    screen
	tinted screen
	view   string
	// runs holds, for each content row as last drawn, the runs of cells that hold text. It is empty while every cell does.
	runs [][]Span
	// Line-level incremental redraw state: cached view lines, self-contained flags, and redrawn row indices.
	drawn   []string
	clean   []int8
	redrawn []int
	hints   []hintSpan
	// buttons lists bottom-border button action IDs in order.
	buttons []string
	// button is the focused button index; first is the first scrolled visible button index.
	button, first int
	// sheets is the FIFO queue of attached sheets; index 0 is active.
	sheets []*entry
	// host is the parent entry displaying this sheet; of is the requesting card (possibly a tab). Nil for non-sheets.
	host *entry
	of   Card
	// lineX0..lineX1 give the clickable screen column range for lineAction on the top border.
	lineX0, lineX1 int
	lineAction     string
	// shownAt and lastKey track sheet arm delay and host typing burst timestamps.
	shownAt, lastKey time.Time
	// chrome caches frame border drawings across frames.
	chrome chrome
	// over manages scrolling when the card view exceeds its content box height.
	over overflow
}

// hintSpan maps stage columns [x0, x1) on the bottom border to a button action.
type hintSpan struct {
	x0, x1 int
	id     string
}

func (e *entry) key() string { return keyOf(e.card) }

// Workspace manages a set of tiled and floating cards with independent focus, zoom, and layout state.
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

// MainCount returns the number of tiles in the master area (at least 1).
func (w *Workspace) MainCount() int { return max(w.main, 1) }

// Cards returns all cards in the workspace, tiles followed by floats.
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

// holds returns the entry containing c directly or via a Holder, scanning tiles then floats without allocating.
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

// liveFloats counts non-closing floating entries.
func (w *Workspace) liveFloats() int {
	n := 0
	for _, e := range w.floats {
		if !e.closing {
			n++
		}
	}
	return n
}

// addFloat appends a floating entry to the top of the stack.
func (w *Workspace) addFloat(e *entry) {
	w.floats = append(w.floats, e)
}

// raise moves a floating entry to the top of the stack.
func (w *Workspace) raise(e *entry) {
	if i := slices.Index(w.floats, e); i >= 0 {
		w.floats = slices.Delete(w.floats, i, i+1)
		w.addFloat(e)
	}
}

// swap exchanges two tiles in the slice and dwindle tree while preserving focus.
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

// neighbor returns the closest non-closing tile adjacent to e in direction d, or nil.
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

// at returns the topmost visible window containing stage point (x, y), checking floats then zoomed or tiled windows.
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

// frame returns the entry's animated stage-coordinate frame box including workspace slide and rattle offset.
func (e *entry) frame() Box {
	x, y, w, h := e.rect.Cells()
	x += int(math.Round(e.shake.Pos))
	if e.ws != nil {
		x += int(math.Round(e.ws.shift.Pos))
	}
	return Box{x, y, w, h}
}

// slotAt returns the tile index whose resting box contains (x, y), or -1.
func (w *Workspace) slotAt(x, y int) int {
	for i, e := range w.tiles {
		if e.box.contains(x, y) {
			return i
		}
	}
	return -1
}

// live returns non-closing tiled entries.
func (w *Workspace) live() []*entry {
	out := make([]*entry, 0, len(w.tiles))
	for _, e := range w.tiles {
		if !e.closing {
			out = append(out, e)
		}
	}
	return out
}

// addTile inserts a tile into the dwindle tree or at the head of the master stack.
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

// insertLeaf splits at (or the last leaf) in the dwindle tree, falling back to the opposite axis or roomiest leaf if needed to preserve
// minimum frame sizes.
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
	// Skip size checks before the tree has been laid out.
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

// removeLeaf removes e from the dwindle tree and promotes its sibling.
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

// flipSplit toggles the split orientation of e's parent node, returning false if e is the root.
func (w *Workspace) flipSplit(e *entry) bool {
	n := w.tree.find(e)
	if n == nil || n.parent == nil {
		return false
	}
	n.parent.vertical = !n.parent.vertical
	return true
}

// splitFor returns the dwindle split node adjacent to edge reg of e, or nil.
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

// cutFits picks a split orientation for b that fits two minimum frames, returning false if neither axis fits.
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

// roomiest returns the largest-area leaf capable of splitting into two minimum frames, along with its split orientation.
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

// rebuildTree reconstructs the dwindle split tree from current tile order.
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
