package hatch

import (
	"fmt"
	"image"
	"math"
	"slices"
	"sort"

	"github.com/nickheyer/icebath/v2/pkg/pet"
)

const (
	cellWidth  = pet.FrameW
	cellHeight = pet.FrameH
	// Alpha at or under which a pixel counts as background
	alphaFloor = 16
	// Room a sprite fitted to a cell leaves around it, and the room every frame keeps once the frames are put on one scale
	cellPad      = 10
	normalizePad = 14
	// Share of the heaviest part of a frame a part beside it must weigh to stay
	sideLobeRatio = 0.18
	// Distance in color from the key under which a pixel of the border flood is background
	keyThreshold = 90.0
)

// One row of the sheet: its state, its place and the frames it holds
type RowSpec struct {
	State       string
	Row, Frames int
}

// Rows of a sheet in the order of petdex, a row of fewer frames than the sheet has columns leaving the rest transparent
var RowSpecs = []RowSpec{
	{"idle", 0, 6}, {"running-right", 1, 8}, {"running-left", 2, 8}, {"waving", 3, 4}, {"jumping", 4, 5},
	{"failed", 5, 8}, {"waiting", 6, 6}, {"running", 7, 6}, {"review", 8, 6},
}

// Rows the second layout of petdex adds: the sixteen ways the pet looks, up first and on clockwise, eight to a row. And the cell of the
// idle row that holds its neutral frame facing front, as pet.Sheet reads them
var LookSpecs = []RowSpec{{"look-1-8", 9, 8}, {"look-9-16", 10, 8}}

const (
	neutralState = "neutral"
	neutralCol   = 6
)

// Pixels of a sheet: eight cells across and a row for each state, two rows more for a pet that looks around
var (
	AtlasWidth    = 8 * cellWidth
	AtlasHeight   = len(RowSpecs) * cellHeight
	LookingHeight = (len(RowSpecs) + len(LookSpecs)) * cellHeight
)

// Rows of a sheet of the layout: the nine, then the two of the ways the pet looks when it looks around
func layout(looking bool) []RowSpec {
	if looking {
		return append(slices.Clone(RowSpecs), LookSpecs...)
	}
	return RowSpecs
}

var neighbours = [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}

// Middle of the values once sorted
func median(values []int) int {
	ordered := append([]int{}, values...)
	sort.Ints(ordered)
	return ordered[len(ordered)/2]
}

// Middle width and middle height of the boxes, each at least one
func medianBoxSize(boxes []Box) (int, int) {
	ws, hs := make([]int, len(boxes)), make([]int, len(boxes))
	for i, b := range boxes {
		ws[i], hs[i] = b[2]-b[0], b[3]-b[1]
	}
	return max(1, median(ws)), max(1, median(hs))
}

// Pixels a flood from the seeds reaches over the pixels it accepts, four ways, breadth first
func flood(w, h int, visited []byte, seeds [][2]int, accept func(x, y int) bool) [][2]int {
	queue := append([][2]int{}, seeds...)
	var pixels [][2]int
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		pixels = append(pixels, p)
		for _, d := range neighbours {
			nx, ny := p[0]+d[0], p[1]+d[1]
			if nx >= 0 && nx < w && ny >= 0 && ny < h && visited[ny*w+nx] == 0 {
				visited[ny*w+nx] = 1
				if accept(nx, ny) {
					queue = append(queue, [2]int{nx, ny})
				}
			}
		}
	}
	return pixels
}

// Pixels a flood from every accepted pixel of the border reaches: the region joined to the edge
func borderFlood(w, h int, visited []byte, accept func(x, y int) bool) [][2]int {
	var border [][2]int
	for x := range w {
		border = append(border, [2]int{x, 0}, [2]int{x, h - 1})
	}
	for y := range h {
		border = append(border, [2]int{0, y}, [2]int{w - 1, y})
	}
	var seeds [][2]int
	for _, p := range border {
		if visited[p[1]*w+p[0]] == 0 && accept(p[0], p[1]) {
			visited[p[1]*w+p[0]] = 1
			seeds = append(seeds, p)
		}
	}
	return flood(w, h, visited, seeds, accept)
}

// Each group of accepted pixels joined four ways that no flood reached yet, in the order of the pixels
func unvisitedComponents(w, h int, visited []byte, accept func(x, y int) bool) [][][2]int {
	var out [][][2]int
	for start := range w * h {
		if visited[start] != 0 {
			continue
		}
		visited[start] = 1
		x, y := start%w, start/w
		if accept(x, y) {
			out = append(out, flood(w, h, visited, [][2]int{{x, y}}, accept))
		}
	}
	return out
}

// Picture with the masked pixels cleared and its alpha worn away by a pixel, which drops the ring the key blended into the edge
func removeMasked(rgba *image.NRGBA, mask []bool) *image.NRGBA {
	out := copyImage(rgba)
	w, h := size(out)
	for y := range h {
		for x := range w {
			if mask[y*w+x] {
				o := pixOff(out, x, y)
				out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = 0, 0, 0, 0
			}
		}
	}
	erodeAlpha3(out)
	return out
}

// Picture with its flat background keyed out: a picture that has a real transparent background only has the holes in its subject
// mended. A vivid key, such as the magenta or green the prompts ask for, is cleared wherever it is. Any other is cleared from the border
// inward. The key is the one given, otherwise the color most of the four corners have
func RemoveBackground(img *image.NRGBA, chromaKey *[3]int, threshold float64) *image.NRGBA {
	rgba := copyImage(img)
	w, h := size(rgba)
	minAlpha, low := 255, 0
	for y := range h {
		for x := range w {
			a := int(rgba.Pix[pixOff(rgba, x, y)+3])
			minAlpha = min(minAlpha, a)
			if a <= alphaFloor {
				low++
			}
		}
	}
	if minAlpha <= alphaFloor && float64(low) > float64(w*h)*0.05 {
		return repairInternalAlphaHoles(rgba)
	}
	px := func(x, y int) []uint8 { o := pixOff(rgba, x, y); return rgba.Pix[o : o+4] }
	var key [3]int
	if chromaKey != nil {
		key = *chromaKey
	} else {
		type count struct {
			k [3]int
			n int
		}
		var counts []count
		for _, c := range [][2]int{{0, 0}, {w - 1, 0}, {0, h - 1}, {w - 1, h - 1}} {
			p := px(c[0], c[1])
			if int(p[3]) <= alphaFloor {
				continue
			}
			k := [3]int{int(p[0]), int(p[1]), int(p[2])}
			found := false
			for i := range counts {
				if counts[i].k == k {
					counts[i].n++
					found = true
				}
			}
			if !found {
				counts = append(counts, count{k, 1})
			}
		}
		key = [3]int{0, 255, 0}
		best := 0
		for _, c := range counts {
			if c.n > best {
				key, best = c.k, c.n
			}
		}
	}
	abs := func(v int) int {
		if v < 0 {
			return -v
		}
		return v
	}
	if max(key[0], key[1], key[2])-min(key[0], key[1], key[2]) >= 120 {
		mask := make([]bool, w*h)
		for y := range h {
			for x := range w {
				p := px(x, y)
				near := abs(int(p[0])-key[0]) <= 48 && abs(int(p[1])-key[1]) <= 48 && abs(int(p[2])-key[2]) <= 48
				mask[y*w+x] = near && int(p[3]) > alphaFloor
			}
		}
		return removeMasked(rgba, mask)
	}
	background := func(x, y int) bool {
		p := px(x, y)
		dr, dg, db := float64(int(p[0])-key[0]), float64(int(p[1])-key[1]), float64(int(p[2])-key[2])
		return int(p[3]) > alphaFloor && math.Sqrt(dr*dr+dg*dg+db*db) <= threshold
	}
	remove := make([]bool, w*h)
	for _, p := range borderFlood(w, h, make([]byte, w*h), background) {
		remove[p[1]*w+p[0]] = true
	}
	return removeMasked(rgba, remove)
}

// repairInternalAlphaHoles fills each pinhole that the subject shuts in with the mean color of its surrounding subject pixels, in place: a
// transparent island no larger than one ten-thousandth of the picture, which a service that returns transparent pictures leaves as noise.
// Larger islands, such as the gap between an arm and the body, are meant to be transparent and stay transparent.
func repairInternalAlphaHoles(rgba *image.NRGBA) *image.NRGBA {
	w, h := size(rgba)
	visited := make([]byte, w*h)
	transparent := func(x, y int) bool { return int(rgba.Pix[pixOff(rgba, x, y)+3]) <= alphaFloor }
	borderFlood(w, h, visited, transparent)
	pinhole := max(4, w*h/10000)
	for _, hole := range unvisitedComponents(w, h, visited, transparent) {
		if len(hole) > pinhole {
			continue
		}
		seen := make(map[[2]int]bool, len(hole))
		for _, p := range hole {
			seen[p] = true
		}
		var sums [3]int
		n := 0
		for _, p := range hole {
			for _, d := range neighbours {
				nx, ny := p[0]+d[0], p[1]+d[1]
				if nx < 0 || nx >= w || ny < 0 || ny >= h || seen[[2]int{nx, ny}] {
					continue
				}
				o := pixOff(rgba, nx, ny)
				if int(rgba.Pix[o+3]) <= alphaFloor {
					continue
				}
				sums[0], sums[1], sums[2] = sums[0]+int(rgba.Pix[o]), sums[1]+int(rgba.Pix[o+1]), sums[2]+int(rgba.Pix[o+2])
				n++
			}
		}
		fill := [4]uint8{0, 0, 0, 255}
		if n > 0 {
			for i := range 3 {
				fill[i] = uint8(roundHalfEven(float64(sums[i]) / float64(n)))
			}
		}
		for _, p := range hole {
			o := pixOff(rgba, p[0], p[1])
			copy(rgba.Pix[o:o+4], fill[:])
		}
	}
	return rgba
}

// Sprite cut to what it shows, made smaller to fit a cell with its room around it, and set in the middle of a transparent cell
func fitToCell(img *image.NRGBA) *image.NRGBA {
	img = dropSideBleed(img)
	bbox, ok := getbbox(img)
	if !ok {
		return blank(cellWidth, cellHeight)
	}
	sprite := crop(img, bbox)
	sw, sh := size(sprite)
	scale := math.Min(math.Min(float64(cellWidth-cellPad)/float64(sw), float64(cellHeight-cellPad)/float64(sh)), 1.0)
	if scale != 1.0 {
		sprite = resizeNearest(sprite, max(1, roundHalfEven(float64(sw)*scale)), max(1, roundHalfEven(float64(sh)*scale)))
		sw, sh = size(sprite)
	}
	return place(sprite, cellWidth, cellHeight, floorDiv(cellWidth-sw, 2), floorDiv(cellHeight-sh, 2))
}

// Columns of a picture that show something, with how much they show
type contentRun struct {
	left, right, mass int
}

// Picture with small parts apart from its subject at its left and right cleared, a wide pose kept whole
func dropSideBleed(img *image.NRGBA) *image.NRGBA {
	w, h := size(img)
	runs := contentRuns(columnProfile(img), 2)
	if len(runs) < 2 {
		return img
	}
	most := 0
	for _, r := range runs {
		most = max(most, r.mass)
	}
	var keep []contentRun
	for _, r := range runs {
		if float64(r.mass) >= float64(most)*sideLobeRatio {
			keep = append(keep, r)
		}
	}
	if len(keep) == len(runs) {
		return img
	}
	out := copyImage(img)
	prev := 0
	for _, r := range append(keep, contentRun{w, w, 0}) {
		if r.left > prev {
			clearRegion(out, Box{prev, 0, r.left, h})
		}
		prev = r.right
	}
	return out
}

// Start and end of each run of indices one after another that is four long at most
func thinGroups(indices []int) [][2]int {
	var out [][2]int
	for i := 0; i < len(indices); {
		j := i
		for j+1 < len(indices) && indices[j+1]-indices[j] == 1 {
			j++
		}
		if j-i+1 <= 4 {
			out = append(out, [2]int{indices[i], indices[j] + 1})
		}
		i = j + 1
	}
	return out
}

// Picture with the thin lines that run across nearly all of it cleared: a floor, a guide or a divider the model drew
func eraseLongAxisLines(img *image.NRGBA) *image.NRGBA {
	out := copyImage(img)
	w, h := size(out)
	opaque := make([]bool, w*h)
	for y := range h {
		for x := range w {
			opaque[y*w+x] = int(out.Pix[pixOff(out, x, y)+3]) > alphaFloor
		}
	}
	var rows, cols []int
	for y := range h {
		n := 0
		for x := range w {
			if opaque[y*w+x] {
				n++
			}
		}
		if float64(n) >= float64(w)*0.85 {
			rows = append(rows, y)
		}
	}
	for x := range w {
		n := 0
		for y := range h {
			if opaque[y*w+x] {
				n++
			}
		}
		if float64(n) >= float64(h)*0.85 {
			cols = append(cols, x)
		}
	}
	for _, g := range thinGroups(rows) {
		clearRegion(out, Box{0, g[0], w, g[1]})
	}
	for _, g := range thinGroups(cols) {
		clearRegion(out, Box{g[0], 0, g[1], h})
	}
	return out
}

// A group of shown pixels joined together, with its box and how many pixels it has
type component struct {
	box  Box
	mass int
}

// Groups of shown pixels of a picture, each as its box and its count of pixels
func componentBoxes(img *image.NRGBA) []component {
	bbox, ok := getbbox(img)
	if !ok {
		return nil
	}
	l0, t0 := bbox[0], bbox[1]
	w, h := bbox[2]-bbox[0], bbox[3]-bbox[1]
	accept := func(x, y int) bool { return int(img.Pix[pixOff(img, l0+x, t0+y)+3]) > alphaFloor }
	var out []component
	for _, group := range unvisitedComponents(w, h, make([]byte, w*h), accept) {
		minX, minY, maxX, maxY := group[0][0], group[0][1], group[0][0], group[0][1]
		for _, p := range group {
			minX, minY, maxX, maxY = min(minX, p[0]), min(minY, p[1]), max(maxX, p[0]), max(maxY, p[1])
		}
		out = append(out, component{Box{l0 + minX, t0 + minY, l0 + maxX + 1, t0 + maxY + 1}, len(group)})
	}
	return out
}

// Picture of a slot with its subject kept, and what lies loose beside it, such as effects and specks, left out
func isolateSlotSubject(img *image.NRGBA) *image.NRGBA {
	rgba := eraseLongAxisLines(img)
	groups := componentBoxes(rgba)
	if len(groups) == 0 {
		return rgba
	}
	main := groups[0]
	for _, c := range groups[1:] {
		if c.mass > main.mass {
			main = c
		}
	}
	ml, mr := main.box[0], main.box[2]
	mw := max(1, mr-ml)
	w, h := size(rgba)
	out := blank(w, h)
	for _, c := range groups {
		left, right := c.box[0], c.box[2]
		overlap := max(0, min(right, mr)-max(left, ml))
		mid := float64(left+right) / 2
		nearMain := float64(ml)-float64(mw)*0.25 <= mid && mid <= float64(mr)+float64(mw)*0.25
		if c.box == main.box || (float64(c.mass) >= math.Max(24, float64(main.mass)*0.035) && (float64(overlap) >= float64(mw)*0.3 || nearMain)) {
			alphaComposite(out, crop(rgba, c.box), c.box[0], c.box[1])
		}
	}
	return out
}

// Whether the box leaves room on all four edges of a picture of w by h: a share of each side, at least 4 pixels, at most 12 across and 16
// down
func hasMargin(w, h int, b Box, fx, fy float64) bool {
	minX, minY := max(4, min(12, roundHalfEven(float64(w)*fx))), max(4, min(16, roundHalfEven(float64(h)*fy)))
	return b[0] >= minX && b[1] >= minY && w-b[2] >= minX && h-b[3] >= minY
}

// Boxes in rows as they lie on the picture, top first, each row left to right
func groupComponentRows(boxes []Box) [][]Box {
	if len(boxes) == 0 {
		return nil
	}
	cy := func(b Box) float64 { return float64(b[1]+b[3]) / 2 }
	_, medH := medianBoxSize(boxes)
	tolerance := math.Max(12, float64(medH)*0.55)
	sorted := append([]Box{}, boxes...)
	sort.SliceStable(sorted, func(i, j int) bool { return cy(sorted[i]) < cy(sorted[j]) })
	var rows [][]Box
	var centers []float64
	for _, box := range sorted {
		idx := -1
		for i, c := range centers {
			if math.Abs(cy(box)-c) <= tolerance {
				idx = i
				break
			}
		}
		if idx < 0 {
			rows = append(rows, []Box{box})
			centers = append(centers, cy(box))
			continue
		}
		rows[idx] = append(rows[idx], box)
		sum := 0.0
		for _, b := range rows[idx] {
			sum += cy(b)
		}
		centers[idx] = sum / float64(len(rows[idx]))
	}
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return centers[order[i]] < centers[order[j]] })
	out := make([][]Box, len(rows))
	for i, o := range order {
		row := rows[o]
		sort.SliceStable(row, func(a, b int) bool { return float64(row[a][0]+row[a][2])/2 < float64(row[b][0]+row[b][2])/2 })
		out[i] = row
	}
	return out
}

// Boxes with the parts of one subject on one row joined, never across the gap between two poses
func mergeRelatedBoxes(boxes []Box) []Box {
	related := func(a, b Box) bool {
		vOverlap, minH := max(0, min(a[3], b[3])-max(a[1], b[1])), max(1, min(a[3]-a[1], b[3]-b[1]))
		gap, minW := max(0, max(a[0], b[0])-min(a[2], b[2])), max(1, min(a[2]-a[0], b[2]-b[0]))
		return float64(vOverlap) >= float64(minH)*0.45 && float64(gap) <= math.Max(14, float64(minW)*0.22)
	}
	boxes = append([]Box{}, boxes...)
	for changed := true; changed; {
		changed = false
		var merged []Box
		used := make([]bool, len(boxes))
		for i, a := range boxes {
			if used[i] {
				continue
			}
			used[i] = true
			for j := i + 1; j < len(boxes); j++ {
				if !used[j] && related(a, boxes[j]) {
					b := boxes[j]
					a = Box{min(a[0], b[0]), min(a[1], b[1]), max(a[2], b[2]), max(a[3], b[3])}
					used[j], changed = true, true
				}
			}
			merged = append(merged, a)
		}
		boxes = merged
	}
	return boxes
}

// componentCrops returns a strip's subjects in reading order as frames, each with room around it. It returns nil when the strip has fewer
// subjects than frames, or when padding is required and a subject lacks room around it. Lines drawn across the strip are cleared for a
// second try.
func componentCrops(strip *image.NRGBA, frameCount int, requirePadding bool) []*image.NRGBA {
	attempt := func(source *image.NRGBA) []*image.NRGBA {
		subjects := significantSubjectBoxes(source, 64)
		if len(subjects) < frameCount {
			return nil
		}
		// A strip with more subjects than frames keeps its largest ones, so a loose speck never takes a pose's place
		if len(subjects) > frameCount {
			sort.SliceStable(subjects, func(i, j int) bool { return boxArea(subjects[i]) > boxArea(subjects[j]) })
			subjects = subjects[:frameCount]
		}
		rows := groupComponentRows(subjects)
		var ordered []Box
		// baselines has each subject's row baseline, the lowest bottom in its row, and rise the tallest run from a row's top to its baseline
		var baselines []int
		rise := 0
		for _, row := range rows {
			top, base := row[0][1], row[0][3]
			for _, b := range row {
				top, base = min(top, b[1]), max(base, b[3])
			}
			rise = max(rise, base-top)
			for range row {
				baselines = append(baselines, base)
			}
			ordered = append(ordered, row...)
		}
		sw, sh := size(source)
		if requirePadding {
			for _, b := range ordered {
				if !hasMargin(sw, sh, b, 0.01, 0.015) {
					return nil
				}
			}
		}
		// A strip drawn on one row keeps every pose at its height in the strip. A strip drawn on several rows sets each pose over its own
		// row's baseline in frames that share one height, so the feet line up across rows and a jump keeps its lift
		multirow := len(rows) > 1
		padY := max(8, roundHalfEven(float64(rise)*0.08))
		var frames []*image.NRGBA
		for i, b := range ordered {
			padX := max(8, roundHalfEven(float64(b[2]-b[0])*0.08))
			cl, cr := 0, sw
			if frameCount != 1 {
				cl, cr = max(0, b[0]-padX), min(sw, b[2]+padX)
			}
			if multirow {
				tall := rise + 2*padY
				frames = append(frames, place(crop(source, b), cr-cl, tall, b[0]-cl, tall-padY-(baselines[i]-b[1])))
				continue
			}
			frames = append(frames, place(crop(source, b), cr-cl, sh, b[0]-cl, b[1]))
		}
		return frames
	}
	if frames := attempt(strip); frames != nil {
		return frames
	}
	return attempt(eraseLongAxisLines(strip))
}

// Strip with narrow transparent bands cut where the frames are meant to part
func severExpectedGutters(strip *image.NRGBA, frameCount int) *image.NRGBA {
	if frameCount <= 1 {
		return strip
	}
	out := copyImage(strip)
	w, h := size(out)
	slot := float64(w) / float64(frameCount)
	half := max(3, min(18, roundHalfEven(slot*0.06)))
	for i := 1; i < frameCount; i++ {
		x := roundHalfEven(float64(i) * slot)
		for y := range h {
			for xx := max(0, x-half); xx < min(w, x+half+1); xx++ {
				out.Pix[pixOff(out, xx, y)+3] = 0
			}
		}
	}
	return out
}

// A slot with its subject kept and what spills in from beside it left out
func cleanSlot(img *image.NRGBA) *image.NRGBA { return dropSideBleed(isolateSlotSubject(img)) }

// Frames of a strip as slots of equal width, each cleaned on its own. nil when padding is asked for and one lacks room around it
func slotCrops(strip *image.NRGBA, frameCount int, requirePadding bool) []*image.NRGBA {
	w, h := size(strip)
	frames := make([]*image.NRGBA, frameCount)
	for i := range frameCount {
		left := roundHalfEven(float64(i) * float64(w) / float64(frameCount))
		right := roundHalfEven(float64(i+1) * float64(w) / float64(frameCount))
		frames[i] = cleanSlot(crop(strip, Box{left, 0, right, h}))
	}
	if requirePadding {
		for _, f := range frames {
			b, ok := getbbox(f)
			fw, fh := size(f)
			if !ok || !hasMargin(fw, fh, b, 0.025, 0.02) {
				return nil
			}
		}
	}
	return frames
}

// Runs of columns whose alpha passes the threshold, each with how much it shows
func contentRuns(profile []int, threshold int) []contentRun {
	var runs []contentRun
	start := -1
	for x := 0; x <= len(profile); x++ {
		v := 0
		if x < len(profile) {
			v = profile[x]
		}
		if v > threshold {
			if start < 0 {
				start = x
			}
		} else if start >= 0 {
			mass := 0
			for _, m := range profile[start:x] {
				mass += m
			}
			runs = append(runs, contentRun{start, x, mass})
			start = -1
		}
	}
	return runs
}

// Columns each frame takes, from the gaps of the strip, the runs across the narrowest gaps joined until there are as many as frames; nil
// for fewer
func frameXRanges(strip *image.NRGBA, frameCount int) [][2]int {
	runs := contentRuns(columnProfile(strip), 2)
	most := 0
	for _, r := range runs {
		most = max(most, r.mass)
	}
	var groups [][2]int
	for _, r := range runs {
		if float64(r.mass) >= float64(most)*0.02 {
			groups = append(groups, [2]int{r.left, r.right})
		}
	}
	if len(groups) < frameCount {
		return nil
	}
	for len(groups) > frameCount {
		gi := 0
		for i := 1; i < len(groups)-1; i++ {
			if groups[i+1][0]-groups[i][1] < groups[gi+1][0]-groups[gi][1] {
				gi = i
			}
		}
		groups[gi][1] = groups[gi+1][1]
		groups = append(groups[:gi+1], groups[gi+2:]...)
	}
	return groups
}

// Boxes of the groups of shown pixels that weigh at least the least given and an eighth of the heaviest, the parts of one subject joined
func significantSubjectBoxes(img *image.NRGBA, minMass int) []Box {
	groups := componentBoxes(img)
	if len(groups) == 0 {
		return nil
	}
	most := 0
	for _, c := range groups {
		most = max(most, c.mass)
	}
	var boxes []Box
	for _, c := range groups {
		if float64(c.mass) >= math.Max(float64(minMass), float64(most)*0.12) {
			boxes = append(boxes, c.box)
		}
	}
	return mergeRelatedBoxes(boxes)
}

// Whether a frame is several times wider than the middle frame and no taller in step, so several poses
func isMultiPoseOutlier(width, height, medW, medH int) bool {
	return float64(width) > math.Max(float64(medW)*3.0, float64(medW+96)) && float64(height) <= float64(medH)*1.6
}

// validateExtractedFrames returns why a row's cut frames can't be used: the wrong count, an empty frame, a frame with separate subjects,
// or a frame several poses wide.
func validateExtractedFrames(frames []*image.NRGBA, frameCount int) error {
	if len(frames) != frameCount {
		return fmt.Errorf("The strip has %d frames instead of %d", len(frames), frameCount)
	}
	var boxes []Box
	for i, f := range frames {
		b, ok := getbbox(f)
		if !ok {
			return fmt.Errorf("Frame %d is empty", i+1)
		}
		if len(significantSubjectBoxes(f, 32)) >= 3 {
			return fmt.Errorf("Frame %d shows several separate subjects", i+1)
		}
		boxes = append(boxes, b)
	}
	if frameCount <= 1 {
		return nil
	}
	medW, medH := medianBoxSize(boxes)
	for i, b := range boxes {
		if isMultiPoseOutlier(b[2]-b[0], b[3]-b[1], medW, medH) {
			return fmt.Errorf("Frame %d is several poses wide", i+1)
		}
	}
	return nil
}

// How a strip is cut into frames: strictly, each subject with room around it, or by any means that gives the count
const (
	Strict  = "components"
	Lenient = "auto"
)

// ExtractStripFrames cuts a drawn strip into frames: its background keyed out, then its subjects with room around them, otherwise equal
// slots with room. A strict cut stops there, and a lenient cut continues with subjects without room, then with the columns between its
// gaps. The frames are fitted to cells when fit is set.
func ExtractStripFrames(data []byte, frameCount int, method string, fit bool) ([]*image.NRGBA, error) {
	loaded, err := decode(data)
	if err != nil {
		return nil, err
	}
	strip := RemoveBackground(loaded, nil, keyThreshold)
	frames := componentCrops(strip, frameCount, true)
	if frames == nil {
		frames = slotCrops(strip, frameCount, true)
	}
	if frames == nil {
		if method == Strict {
			return nil, fmt.Errorf("The strip does not have %d poses with room around each", frameCount)
		}
		frames = componentCrops(strip, frameCount, false)
	}
	if frames == nil {
		frames = salvageFrames(strip, frameCount)
	}
	if err := validateExtractedFrames(frames, frameCount); err != nil {
		return nil, err
	}
	if !fit {
		return frames, nil
	}
	out := make([]*image.NRGBA, len(frames))
	for i, f := range frames {
		out[i] = fitToCell(f)
	}
	return out, nil
}

// Frames of a strip by the last means: the columns its gaps give, its expected gaps cut first where they give too few, otherwise equal
// slots
func salvageFrames(strip *image.NRGBA, frameCount int) []*image.NRGBA {
	source, ranges := strip, frameXRanges(strip, frameCount)
	if ranges == nil {
		source = severExpectedGutters(strip, frameCount)
		ranges = frameXRanges(source, frameCount)
	}
	if ranges == nil {
		return slotCrops(source, frameCount, false)
	}
	w, h := size(source)
	pad := max(2, min(16, roundHalfEven(float64(w)/float64(max(1, frameCount))*0.04)))
	out := make([]*image.NRGBA, len(ranges))
	for i, r := range ranges {
		out[i] = cleanSlot(crop(source, Box{max(0, r[0]-pad), 0, min(w, r[1]+pad), h}))
	}
	return out
}

// Shift of the profile that lines it up best with the reference, by their products, the smallest shift winning a tie
func bestShift(ref, prof []int, window int) int {
	n := len(ref)
	best, bestScore := -window, int64(math.MinInt64)
	for d := -window; d <= window; d++ {
		var score int64
		for x := max(0, d); x < min(n, n+d); x++ {
			score += int64(ref[x]) * int64(prof[x-d])
		}
		if score > bestScore {
			best, bestScore = d, score
		}
	}
	return best
}

// The frames of one state, in the order they play
type StateFrames struct {
	State  string
	Frames []*image.NRGBA
}

// Every frame put in a cell on one scale and one baseline shared by every state, each state's frames lined up with each other first, so
// the pet never slides nor swells from frame to frame or state to state
func NormalizeCells(framesByState []StateFrames, pad int) map[string][]*image.NRGBA {
	out := map[string][]*image.NRGBA{}
	type prep struct {
		state   string
		aligned []*image.NRGBA
		union   Box
		poseH   int
	}
	var prepared []prep
	targetW, targetH := cellWidth-pad, cellHeight-pad
	for _, sf := range framesByState {
		shows := false
		for _, f := range sf.Frames {
			if _, ok := getbbox(f); ok {
				shows = true
			}
		}
		if !shows {
			blanks := make([]*image.NRGBA, len(sf.Frames))
			for i := range blanks {
				blanks[i] = blank(cellWidth, cellHeight)
			}
			out[sf.State] = blanks
			continue
		}
		w0, h0 := 0, 0
		for _, f := range sf.Frames {
			fw, fh := size(f)
			w0, h0 = max(w0, fw), max(h0, fh)
		}
		// Smaller frames are centred across and set on the floor, so the column profiles start lined up and the feet share a baseline before
		// the profiles are matched
		canvas := make([]*image.NRGBA, len(sf.Frames))
		profiles := make([][]int, len(sf.Frames))
		for i, f := range sf.Frames {
			if fw, fh := size(f); fw == w0 && fh == h0 {
				canvas[i] = f
			} else {
				canvas[i] = place(f, w0, h0, (w0-fw)/2, h0-fh)
			}
			profiles[i] = columnProfile(canvas[i])
		}
		ref := make([]int, w0)
		for x := range w0 {
			column := make([]int, len(profiles))
			for i, p := range profiles {
				column[i] = p[x]
			}
			ref[x] = median(column)
		}
		window := max(8, w0/5)
		aligned := make([]*image.NRGBA, len(canvas))
		var boxes []Box
		var heights []int
		for i, f := range canvas {
			aligned[i] = place(f, w0+2*window, h0, window+bestShift(ref, profiles[i], window), 0)
			if b, ok := getbbox(aligned[i]); ok {
				boxes = append(boxes, b)
				heights = append(heights, b[3]-b[1])
			}
		}
		union := boxes[0]
		for _, b := range boxes[1:] {
			union = Box{min(union[0], b[0]), min(union[1], b[1]), max(union[2], b[2]), max(union[3], b[3])}
		}
		prepared = append(prepared, prep{sf.State, aligned, union, median(heights)})
	}
	if len(prepared) == 0 {
		return out
	}
	k := float64(targetH)
	for _, p := range prepared {
		k = math.Min(k, math.Min(float64(targetH)*float64(p.poseH)/float64(max(1, p.union[3]-p.union[1])),
			float64(targetW)*float64(p.poseH)/float64(max(1, p.union[2]-p.union[0]))))
	}
	for _, p := range prepared {
		scale := k / float64(max(1, p.poseH))
		sw := max(1, roundHalfEven(float64(p.union[2]-p.union[0])*scale))
		sh := max(1, roundHalfEven(float64(p.union[3]-p.union[1])*scale))
		ox, oy := roundHalfEven(float64(cellWidth-sw)/2), (cellHeight-pad/2)-sh
		frames := make([]*image.NRGBA, len(p.aligned))
		for i, a := range p.aligned {
			c := crop(a, p.union)
			if cw, ch := size(c); cw != sw || ch != sh {
				c = resizeNearest(c, sw, sh)
			}
			frames[i] = place(c, cellWidth, cellHeight, ox, oy)
		}
		out[p.state] = frames
	}
	return out
}

// One frame of a picture on its own, its background keyed out: fitted to a cell when fit, otherwise left for NormalizeCells
func SingleFrame(data []byte, fit bool) (*image.NRGBA, error) {
	loaded, err := decode(data)
	if err != nil {
		return nil, err
	}
	keyed := RemoveBackground(loaded, nil, keyThreshold)
	if fit {
		return fitToCell(keyed), nil
	}
	return dropSideBleed(keyed), nil
}

// Copy of a picture whose fully transparent pixels hold no color, so nothing of the key shows at an edge
func ClearTransparentRGB(img *image.NRGBA) *image.NRGBA {
	out := copyImage(img)
	for i := 3; i < len(out.Pix); i += 4 {
		if out.Pix[i] == 0 {
			out.Pix[i-3], out.Pix[i-2], out.Pix[i-1] = 0, 0, 0
		}
	}
	return out
}

// Each frame mirrored left to right
func MirrorFrames(frames []*image.NRGBA) []*image.NRGBA {
	out := make([]*image.NRGBA, len(frames))
	for i, f := range frames {
		out[i] = flipLeftRight(f)
	}
	return out
}

// Sheet of the frames of each state, each row's frames in its cells from the left, a row of fewer frames leaving the rest transparent; a
// pet that looks around takes the two rows of the ways it looks and its neutral frame beside the frames of idle
func ComposeAtlas(framesByState map[string][]*image.NRGBA, looking bool) *image.NRGBA {
	height := AtlasHeight
	if looking {
		height = LookingHeight
	}
	atlas := blank(AtlasWidth, height)
	put := func(frame *image.NRGBA, col, row int) {
		cell := frame
		if w, h := size(frame); w != cellWidth || h != cellHeight {
			cell = fitToCell(frame)
		}
		alphaComposite(atlas, cell, col*cellWidth, row*cellHeight)
	}
	for _, spec := range layout(looking) {
		frames := framesByState[spec.State]
		if len(frames) > spec.Frames {
			frames = frames[:spec.Frames]
		}
		for col, frame := range frames {
			put(frame, col, spec.Row)
		}
	}
	if neutral := framesByState[neutralState]; looking && len(neutral) > 0 {
		put(neutral[0], neutralCol, 0)
	}
	return ClearTransparentRGB(atlas)
}

// AtlasValidation is a sheet check's result: whether the sheet can be used, its size, its errors and warnings, and its filled states.
type AtlasValidation struct {
	OK               bool
	Width, Height    int
	Errors, Warnings []string
	FilledStates     []string
}

// ValidateAtlas checks a sheet: its size for the first or the second layout, its filled states, that no state shrank or has a frame with
// several poses, and that no clear pixel kept a color.
func ValidateAtlas(atlas *image.NRGBA) AtlasValidation {
	w, h := size(atlas)
	v := AtlasValidation{Width: w, Height: h, Errors: []string{}, Warnings: []string{}, FilledStates: []string{}}
	if w == AtlasWidth && (h == AtlasHeight || h == LookingHeight) {
		v.Errors, v.Warnings, v.FilledStates = checkAtlasCells(atlas, h == LookingHeight)
	} else {
		v.Errors = []string{fmt.Sprintf("The sheet is %dx%d pixels instead of %dx%d or %dx%d.", w, h, AtlasWidth, AtlasHeight, AtlasWidth,
			LookingHeight)}
	}
	v.OK = len(v.Errors) == 0
	return v
}

// checkAtlasCells returns a correctly sized sheet's errors, warnings and filled states.
func checkAtlasCells(atlas *image.NRGBA, looking bool) ([]string, []string, []string) {
	errs, warnings, filled := []string{}, []string{}, []string{}
	type stateBoxes struct {
		state string
		boxes []Box
	}
	var byState []stateBoxes
	for _, spec := range layout(looking) {
		shows := false
		var boxes []Box
		for c := range spec.Frames {
			cell := crop(atlas, Box{c * cellWidth, spec.Row * cellHeight, (c + 1) * cellWidth, (spec.Row + 1) * cellHeight})
			if b, ok := getbbox(cell); ok {
				shows = true
				boxes = append(boxes, b)
			}
		}
		if shows {
			filled = append(filled, spec.State)
			byState = append(byState, stateBoxes{spec.State, boxes})
		} else {
			warnings = append(warnings, fmt.Sprintf("The %s moves could not be drawn, so the pet rests there instead.", Words(spec.State)))
		}
	}
	if len(filled) == 0 {
		errs = append(errs, "The sheet has no frames.")
	}
	var all []Box
	for _, sb := range byState {
		all = append(all, sb.boxes...)
	}
	globalW, globalH := 0, 0
	if len(all) > 0 {
		globalW, globalH = medianBoxSize(all)
		if globalH < max(56, roundHalfEven(float64(cellHeight)*0.28)) {
			errs = append(errs, fmt.Sprintf("The pet came out too small: a typical frame is %d pixels high.", globalH))
		}
	}
	for _, sb := range byState {
		if len(sb.boxes) <= 1 {
			continue
		}
		medW, medH := medianBoxSize(sb.boxes)
		maxW, maxH := 0, 0
		for _, b := range sb.boxes {
			maxW, maxH = max(maxW, b[2]-b[0]), max(maxH, b[3]-b[1])
		}
		if isMultiPoseOutlier(maxW, maxH, medW, medH) {
			errs = append(errs, fmt.Sprintf("The %s moves have a frame with several poses.", Words(sb.state)))
		}
		collapsed := medW < max(32, roundHalfEven(float64(globalW)*0.42)) || medH < max(40, roundHalfEven(float64(globalH)*0.50))
		if globalW != 0 && globalH != 0 && collapsed {
			errs = append(errs, fmt.Sprintf("The %s moves came out smaller than the rest: %dx%d pixels instead of %dx%d.", Words(sb.state), medW,
				medH, globalW, globalH))
		}
	}
	residue := 0
	for i := 3; i < len(atlas.Pix); i += 4 {
		if atlas.Pix[i] == 0 && (atlas.Pix[i-3] != 0 || atlas.Pix[i-2] != 0 || atlas.Pix[i-1] != 0) {
			residue++
		}
	}
	if residue > 0 {
		errs = append(errs, fmt.Sprintf("%d clear pixels kept a color.", residue))
	}
	return errs, warnings, filled
}
