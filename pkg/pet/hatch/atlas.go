package hatch

import (
	"fmt"
	"image"
	"math"
	"slices"
	"sort"

	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

const (
	cellWidth  = pet.FrameW
	cellHeight = pet.FrameH
	// Alpha threshold at or below which a pixel counts as background.
	alphaFloor = 16
	// Padding in pixels around fitted cell sprites and across normalized animation frames.
	cellPad      = 10
	normalizePad = 14
	// Minimum horizontal run mass ratio relative to the largest run to retain side fragments.
	sideLobeRatio = 0.18
	// Maximum Euclidean RGB distance from the key color during border flood-fill.
	keyThreshold = 90.0
)

// RowSpec defines a sprite sheet row's state name, row index, and frame count.
type RowSpec struct {
	State       string
	Row, Frames int
}

// RowSpecs defines the standard 9-row petdex sprite sheet layout.
var RowSpecs = []RowSpec{
	{"idle", 0, 6}, {"running-right", 1, 8}, {"running-left", 2, 8}, {"waving", 3, 4}, {"jumping", 4, 5},
	{"failed", 5, 8}, {"waiting", 6, 6}, {"running", 7, 6}, {"review", 8, 6},
}

// LookSpecs defines the two extra rows (16 directional gaze frames) for v2 looking sheets.
var LookSpecs = []RowSpec{{"look-1-8", 9, 8}, {"look-9-16", 10, 8}}

const (
	neutralState = "neutral"
	neutralCol   = 6
)

// Row counts of the standard and looking layouts, which are len(RowSpecs) and len(LookSpecs).
const (
	atlasRows = 9
	lookRows  = 2
)

// Pixel dimensions of standard and v2 looking sprite sheets.
const (
	AtlasWidth    = 8 * cellWidth
	AtlasHeight   = atlasRows * cellHeight
	LookingHeight = (atlasRows + lookRows) * cellHeight
)

// layout returns RowSpecs, appending LookSpecs when looking is true.
func layout(looking bool) []RowSpec {
	if looking {
		return append(slices.Clone(RowSpecs), LookSpecs...)
	}
	return RowSpecs
}

var neighbours = [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}

// median returns the middle value from a sorted copy of values.
func median(values []int) int {
	ordered := append([]int{}, values...)
	sort.Ints(ordered)
	return ordered[len(ordered)/2]
}

// medianBoxSize returns the median width and height across boxes, clamped to at least 1x1.
func medianBoxSize(boxes []Box) (int, int) {
	ws, hs := make([]int, len(boxes)), make([]int, len(boxes))
	for i, b := range boxes {
		ws[i], hs[i] = b[2]-b[0], b[3]-b[1]
	}
	return max(1, median(ws)), max(1, median(hs))
}

// flood performs a 4-connected breadth-first search from seeds over pixels accepted by accept.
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

// borderFlood returns all 4-connected accepted pixels reachable from the image edges.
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

// unvisitedComponents returns all remaining 4-connected accepted components in scanline order.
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

// removeMasked clears masked pixels and erodes alpha by 1px to remove key-color fringe.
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

// RemoveBackground removes flat backgrounds using chromaKey (or the dominant corner color),
// or repairs internal alpha pinholes if the image already has transparency.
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

// repairInternalAlphaHoles fills enclosed transparent pinholes (up to 0.01% of image area) with
// the mean color of adjacent opaque pixels, leaving larger intentional cutouts transparent.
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

// fitToCell trims side bleed, crops to opaque bounds, scales down if needed, and centers the sprite in a cell.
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

// contentRun represents a contiguous horizontal span of non-transparent columns and its alpha mass.
type contentRun struct {
	left, right, mass int
}

// dropSideBleed clears low-mass horizontal fragments separated from the main subject.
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

// thinGroups returns [start, end) ranges for contiguous index runs of length at most 4.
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

// eraseLongAxisLines clears thin horizontal or vertical lines spanning at least 85% of the image.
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

// component records the bounding box and pixel count of a connected opaque region.
type component struct {
	box  Box
	mass int
}

// componentBoxes returns bounding boxes and pixel counts for all 4-connected opaque regions.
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

// isolateSlotSubject removes axis lines and retains only the primary subject and nearby components.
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

// hasMargin reports whether b leaves proportional edge margins (4-12px horizontal, 4-16px vertical) inside w by h.
func hasMargin(w, h int, b Box, fx, fy float64) bool {
	minX, minY := max(4, min(12, roundHalfEven(float64(w)*fx))), max(4, min(16, roundHalfEven(float64(h)*fy)))
	return b[0] >= minX && b[1] >= minY && w-b[2] >= minX && h-b[3] >= minY
}

// groupComponentRows clusters boxes into top-to-bottom rows, sorted left-to-right within each row.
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

// mergeRelatedBoxes combines horizontally adjacent boxes that overlap vertically.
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

// componentCrops extracts frameCount subjects in reading order, retrying after clearing axis lines if needed.
func componentCrops(strip *image.NRGBA, frameCount int, requirePadding bool) []*image.NRGBA {
	attempt := func(source *image.NRGBA) []*image.NRGBA {
		subjects := significantSubjectBoxes(source, 64)
		if len(subjects) < frameCount {
			return nil
		}
		// Keep only the largest components when extra specks exceed frameCount.
		if len(subjects) > frameCount {
			sort.SliceStable(subjects, func(i, j int) bool { return boxArea(subjects[i]) > boxArea(subjects[j]) })
			subjects = subjects[:frameCount]
		}
		rows := groupComponentRows(subjects)
		var ordered []Box
		// Track each row's bottom baseline and maximum row height (rise) for multi-row alignment.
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
		// Single-row strips keep original vertical positions. Multi-row strips align poses to a shared row baseline.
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

// severExpectedGutters cuts narrow transparent dividers at expected equal-width frame boundaries.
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

// cleanSlot isolates the main subject and removes side bleed from a single frame slot.
func cleanSlot(img *image.NRGBA) *image.NRGBA { return dropSideBleed(isolateSlotSubject(img)) }

// slotCrops slices strip into frameCount equal-width slots, returning nil if requirePadding fails.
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

// contentRuns finds contiguous column spans with alpha above threshold.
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

// frameXRanges partitions strip columns into frameCount intervals by merging the narrowest gaps.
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

// significantSubjectBoxes returns merged bounding boxes for components meeting the mass threshold.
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

// isMultiPoseOutlier detects frames abnormally wide relative to median frame dimensions.
func isMultiPoseOutlier(width, height, medW, medH int) bool {
	return float64(width) > math.Max(float64(medW)*3.0, float64(medW+96)) && float64(height) <= float64(medH)*1.6
}

// validateExtractedFrames checks that extracted frames match frameCount and contain single non-empty poses.
func validateExtractedFrames(frames []*image.NRGBA, frameCount int) error {
	if len(frames) != frameCount {
		return fmt.Errorf("strip has %d frames, expected %d", len(frames), frameCount)
	}
	var boxes []Box
	for i, f := range frames {
		b, ok := getbbox(f)
		if !ok {
			return fmt.Errorf("frame %d is empty", i+1)
		}
		if len(significantSubjectBoxes(f, 32)) >= 3 {
			return fmt.Errorf("frame %d contains multiple separate subjects", i+1)
		}
		boxes = append(boxes, b)
	}
	if frameCount <= 1 {
		return nil
	}
	medW, medH := medianBoxSize(boxes)
	for i, b := range boxes {
		if isMultiPoseOutlier(b[2]-b[0], b[3]-b[1], medW, medH) {
			return fmt.Errorf("frame %d spans multiple poses", i+1)
		}
	}
	return nil
}

// Extraction modes for splitting a generated strip into frames.
const (
	Strict  = "components"
	Lenient = "auto"
)

// ExtractStripFrames removes the strip background, slices out frameCount poses using method (Strict or Lenient),
// validates them, and optionally fits each pose into a standard cell.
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
			return nil, fmt.Errorf("strip does not contain %d padded poses", frameCount)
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

// salvageFrames splits strip using gap ranges, cutting expected gutters or falling back to equal slots.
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

// bestShift finds the horizontal offset maximizing dot-product correlation between prof and ref.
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

// StateFrames pairs a state name with its ordered animation frames.
type StateFrames struct {
	State  string
	Frames []*image.NRGBA
}

// NormalizeCells aligns per-state frames horizontally and scales all states onto a uniform cell baseline.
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
		// Center smaller frames horizontally on a shared bottom baseline before profile matching.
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

// SingleFrame decodes a standalone image, removes its background, and optionally fits it to a cell.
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

// ClearTransparentRGB zeroes RGB channels on fully transparent pixels to prevent key-color bleeding.
func ClearTransparentRGB(img *image.NRGBA) *image.NRGBA {
	out := copyImage(img)
	for i := 3; i < len(out.Pix); i += 4 {
		if out.Pix[i] == 0 {
			out.Pix[i-3], out.Pix[i-2], out.Pix[i-1] = 0, 0, 0
		}
	}
	return out
}

// MirrorFrames returns a horizontally flipped copy of each frame.
func MirrorFrames(frames []*image.NRGBA) []*image.NRGBA {
	out := make([]*image.NRGBA, len(frames))
	for i, f := range frames {
		out[i] = flipLeftRight(f)
	}
	return out
}

// ComposeAtlas arranges normalized state frames into a sprite sheet grid (including v2 look rows and neutral cell when looking is true).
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

// AtlasValidation reports the dimensions, errors, warnings, and populated states of a sprite sheet.
type AtlasValidation struct {
	OK               bool
	Width, Height    int
	Errors, Warnings []string
	FilledStates     []string
}

// ValidateAtlas verifies sprite sheet dimensions, non-empty states, pose proportions, and transparent pixel cleanliness.
func ValidateAtlas(atlas *image.NRGBA) AtlasValidation {
	w, h := size(atlas)
	v := AtlasValidation{Width: w, Height: h, Errors: []string{}, Warnings: []string{}, FilledStates: []string{}}
	if w == AtlasWidth && (h == AtlasHeight || h == LookingHeight) {
		v.Errors, v.Warnings, v.FilledStates = checkAtlasCells(atlas, h == LookingHeight)
	} else {
		v.Errors = []string{fmt.Sprintf("Sprite sheet is %dx%d pixels, expected %dx%d or %dx%d.", w, h, AtlasWidth, AtlasHeight, AtlasWidth,
			LookingHeight)}
	}
	v.OK = len(v.Errors) == 0
	return v
}

// checkAtlasCells inspects each cell of a correctly sized sprite sheet for errors, warnings, and populated states.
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
			warnings = append(warnings, fmt.Sprintf("Missing %s animation. Falling back to idle.", Words(spec.State)))
		}
	}
	if len(filled) == 0 {
		errs = append(errs, "Sprite sheet contains no frames.")
	}
	var all []Box
	for _, sb := range byState {
		all = append(all, sb.boxes...)
	}
	globalW, globalH := 0, 0
	if len(all) > 0 {
		globalW, globalH = medianBoxSize(all)
		if globalH < max(56, roundHalfEven(float64(cellHeight)*0.28)) {
			errs = append(errs, fmt.Sprintf("Generated sprites are too small (median height %d pixels).", globalH))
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
			errs = append(errs, fmt.Sprintf("The %s animation contains a multi-pose frame.", Words(sb.state)))
		}
		collapsed := medW < max(32, roundHalfEven(float64(globalW)*0.42)) || medH < max(40, roundHalfEven(float64(globalH)*0.50))
		if globalW != 0 && globalH != 0 && collapsed {
			errs = append(errs, fmt.Sprintf("The %s animation is undersized (%dx%d pixels vs. %dx%d median).", Words(sb.state), medW,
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
		errs = append(errs, fmt.Sprintf("%d transparent pixels have non-zero RGB values.", residue))
	}
	return errs, warnings, filled
}
