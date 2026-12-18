package tty

// screen models the current terminal cell grid, cursor position, pen, link, and charset state.
type screen struct {
	w, h  int
	cells []Cell
	known []bool
	// cx and cy track the cursor position when xok and yok are true.
	cx, cy     int
	xok, yok   bool
	pen        Style
	link       uint32
	penok      bool
	dec, decok bool
	// pixels tracks whether pixel graphics were drawn since the last full clear.
	pixels bool
	out    []byte
	links  *linkTable
	// Per-row cell hashes and dirty tracking for scroll planning.
	hashes  []uint64
	hashed  []bool
	touched bool
}

// newScreen allocates a w x h screen model with unknown initial state.
func newScreen(w, h int, links *linkTable) *screen {
	s := &screen{links: links}
	s.resize(w, h)
	return s
}

// resize updates screen dimensions and invalidates all state.
func (s *screen) resize(w, h int) {
	s.w, s.h = w, h
	if cap(s.cells) < w*h {
		s.cells = make([]Cell, w*h)
		s.known = make([]bool, w*h)
	}
	s.cells, s.known = s.cells[:w*h], s.known[:w*h]
	if cap(s.hashes) < h {
		s.hashes, s.hashed = make([]uint64, h), make([]bool, h)
	}
	s.hashes, s.hashed = s.hashes[:h], s.hashed[:h]
	s.forget()
}

// forget invalidates all tracked cells, cursor, pen, and charset state.
func (s *screen) forget() {
	for i := range s.known {
		s.known[i] = false
	}
	clear(s.hashed)
	s.touched = true
	s.disturb()
}

// touch marks row y's hash dirty and flags the screen as modified.
func (s *screen) touch(y int) {
	if y >= 0 && y < len(s.hashed) {
		s.hashed[y] = false
	}
	s.touched = true
}

// hashOf returns the maphash for row y, or 0 if any cell is unknown.
func (s *screen) hashOf(y int) uint64 {
	if !s.hashed[y] {
		s.hashes[y], s.hashed[y] = rowHash(s.row(y), s.rowKnown(y)), true
	}
	return s.hashes[y]
}

// holds reports whether every cell in row y is known and equals row.
func (s *screen) holds(y int, row []want) bool {
	cells, known := s.row(y), s.rowKnown(y)
	for x := range row {
		if !known[x] || cells[x] != row[x].Cell {
			return false
		}
	}
	return true
}

// disturb marks cursor, pen, and charset state unknown after external writes.
func (s *screen) disturb() {
	s.xok, s.yok, s.penok, s.decok = false, false, false, false
}

// row returns the model cells for row y.
func (s *screen) row(y int) []Cell { return s.cells[y*s.w : (y+1)*s.w] }

// rowKnown returns the known flags for row y.
func (s *screen) rowKnown(y int) []bool { return s.known[y*s.w : (y+1)*s.w] }

// raw appends raw bytes to the output buffer.
func (s *screen) raw(b string) { s.out = append(s.out, b...) }

// cursor stores coordinates and validity flags.
type cursor struct {
	x, y     int
	xok, yok bool
}

// cursor returns the model's current cursor state.
func (s *screen) cursor() cursor { return cursor{s.cx, s.cy, s.xok, s.yok} }

// motion appends the shortest cursor movement sequence to (x, y).
func motion(b []byte, c cursor, x, y, h int) []byte {
	if c.xok && c.yok && c.x == x && c.y == y {
		return b
	}
	var scratch [48]byte
	best := cup(scratch[:0], x, y)
	if !c.yok {
		return append(b, best...)
	}
	try := func(seq []byte) {
		if len(seq) < len(best) {
			best = append(best[:0:0], seq...)
		}
	}
	if c.y == y {
		try(horiz(nil, c.x, c.xok, x))
		return append(b, best...)
	}
	var vert [][]byte
	if dy := y - c.y; dy > 0 {
		if dy <= 4 && y < h {
			vert = append(vert, repeatByte('\n', dy))
		}
		vert = append(vert, csiN('B', dy))
	} else {
		vert = append(vert, csiN('A', -dy))
	}
	vert = append(vert, append(num([]byte("\x1b["), y+1), 'd'))
	for _, v := range vert {
		if c.xok && c.x == x {
			try(v)
		}
		if x == 0 {
			try(append([]byte{'\r'}, v...))
		}
		try(append(append([]byte(nil), v...), horiz(nil, c.x, c.xok, x)...))
	}
	return append(b, best...)
}

// motionCost returns the byte length of the shortest movement to (x, y).
func motionCost(c cursor, x, y, h int) int {
	var buf [48]byte
	return len(motion(buf[:0], c, x, y, h))
}

// horiz appends the shortest horizontal cursor move within a row to column x.
func horiz(b []byte, fx int, fxok bool, x int) []byte {
	best := append(num(append(b[:0:0], "\x1b["...), x+1), 'G')
	if x == 0 {
		best = []byte{'\r'}
	}
	if !fxok {
		return append(b, best...)
	}
	try := func(c []byte) {
		if len(c) < len(best) {
			best = c
		}
	}
	switch dx := x - fx; {
	case dx == 0:
		return b
	case dx > 0:
		try(csiN('C', dx))
	default:
		if -dx <= 3 {
			try(repeatByte('\b', -dx))
		}
		try(csiN('D', -dx))
	}
	return append(b, best...)
}

// cup appends a CUP sequence to (x, y), omitting default 1,1 parameters.
func cup(b []byte, x, y int) []byte {
	b = append(b, "\x1b["...)
	switch {
	case x == 0 && y == 0:
	case x == 0:
		b = num(b, y+1)
	default:
		b = append(num(b, y+1), ';')
		b = num(b, x+1)
	}
	return append(b, 'H')
}

// csiN appends a CSI sequence with optional repeat count.
func csiN(final byte, n int) []byte {
	b := []byte("\x1b[")
	if n != 1 {
		b = num(b, n)
	}
	return append(b, final)
}

// repeatByte returns n copies of byte c.
func repeatByte(c byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return b
}

// moveTo emits the shortest sequence to move the cursor to (x, y) and updates cursor state.
func (s *screen) moveTo(x, y int) {
	if !(s.xok && s.yok && s.cx == x && s.cy == y) {
		s.out = motion(s.out, s.cursor(), x, y, s.h)
	}
	s.cx, s.cy, s.xok, s.yok = x, y, true, true
}

// setPen emits minimal SGR and OSC 8 sequences to reach style st and link.
func (s *screen) setPen(st Style, link uint32) {
	if !s.penok || s.pen != st {
		s.out = appendSGR(s.out, s.pen, s.penok, st)
	}
	if !s.penok || s.link != link {
		s.out = s.links.appendOSC8(s.out, link)
	}
	s.pen, s.link, s.penok = st, link, true
}

// charset switches between ASCII and DEC special graphics character sets.
func (s *screen) charset(dec bool) {
	if s.decok && s.dec == dec {
		return
	}
	if dec {
		s.raw("\x1b(0")
	} else {
		s.raw("\x1b(B")
	}
	s.dec, s.decok = dec, true
}

// unsplit invalidates halves of wide clusters overlapped by columns [a, b).
func (s *screen) unsplit(y, a, b int) {
	s.touch(y)
	row, known := s.row(y), s.rowKnown(y)
	for x := a; x > 0 && x < s.w && row[x].covered(); x-- {
		known[x-1] = false
	}
	for x := b; x < s.w && row[x].covered(); x++ {
		known[x] = false
	}
}

// print outputs cell c using encoding e and advances the cursor.
func (s *screen) print(c Cell, e enc) {
	x, y := s.cx, s.cy
	dec := e == encDEC
	s.charset(dec)
	s.ride(c.Rider, x, y, dec)
	switch e {
	case encDEC:
		s.out = append(s.out, decGraphics()[c.Text])
	case encSized:
		s.out = append(s.out, "\x1b]66;w="...)
		s.out = num(s.out, int(c.Width))
		s.out = append(s.out, ';')
		s.out = append(s.out, c.Text...)
		s.out = append(s.out, '\a')
	default:
		s.out = append(s.out, c.Text...)
	}
	w := int(c.Width)
	back := x + w
	if back >= s.w {
		back = -1
	}
	s.ride(c.After, back, y, dec)
	s.unsplit(y, x, x+w)
	row, known := s.row(y), s.rowKnown(y)
	for i := 0; i < w && x+i < s.w; i++ {
		if i == 0 {
			row[x] = c
		} else {
			row[x+i] = coveredCell
		}
		known[x+i] = true
	}
	if back < 0 {
		s.xok = false
		return
	}
	s.cx = back
}

// printBlind outputs a cell with unmeasured width and marks affected columns unknown.
func (s *screen) printBlind(c Cell) {
	x, y := s.cx, s.cy
	s.charset(false)
	s.ride(c.Rider, x, y, false)
	s.out = append(s.out, c.Text...)
	s.ride(c.After, -1, y, false)
	end := min(x+widthBound(c.Text), s.w)
	s.unsplit(y, x, end)
	known := s.rowKnown(y)
	for i := x; i < end; i++ {
		known[i] = false
	}
	s.xok = false
}

// ride emits a cell-attached sequence and restores cursor, pen, and charset if it moved them.
func (s *screen) ride(seq string, x, y int, dec bool) {
	if seq == "" {
		return
	}
	pen, link, penok := s.pen, s.link, s.penok
	s.raw(seq)
	e := effectOf([]byte(seq))
	s.pixels = s.pixels || e.pixels
	if !e.cursor {
		return
	}
	s.disturb()
	if x >= 0 {
		s.moveTo(x, y)
	}
	if penok {
		s.setPen(pen, link)
	}
	s.charset(dec)
}

// repeat repeats the previous cell n times via REP.
func (s *screen) repeat(n int) {
	c := s.row(s.cy)[s.cx-1]
	s.out = append(s.out, csiN('b', n)...)
	x, y := s.cx, s.cy
	s.unsplit(y, x, x+n)
	row, known := s.row(y), s.rowKnown(y)
	for i := 0; i < n && x+i < s.w; i++ {
		row[x+i], known[x+i] = c, true
	}
	if x+n >= s.w {
		s.xok = false
		return
	}
	s.cx = x + n
}

// eraseChars erases n cells from the cursor via ECH.
func (s *screen) eraseChars(n int) {
	s.out = append(s.out, csiN('X', n)...)
	s.blankRange(s.cy, s.cx, min(s.cx+n, s.w))
}

// eraseLine erases to the end of row via EL.
func (s *screen) eraseLine() {
	s.raw("\x1b[K")
	s.blankRange(s.cy, s.cx, s.w)
}

// eraseScreen erases the entire screen via ED 2 and clears pixel tracking.
func (s *screen) eraseScreen() {
	s.raw("\x1b[2J")
	for y := 0; y < s.h; y++ {
		s.blankRange(y, 0, s.w)
	}
	s.pixels = false
}

// blankRange marks [a, b) in row y as blank cells in the current pen background.
func (s *screen) blankRange(y, a, b int) {
	s.unsplit(y, a, b)
	blank := Cell{Text: " ", Width: 1, Style: Style{Bg: s.pen.Bg}}
	plain := s.penok && s.link == 0 && s.pen == blank.Style
	row, known := s.row(y), s.rowKnown(y)
	for x := a; x < b; x++ {
		row[x], known[x] = blank, plain
	}
}

// shiftUp scrolls rows [a, b] up by n and marks vacated bottom rows unknown.
func (s *screen) shiftUp(a, b, n int) {
	for y := a; y <= b-n; y++ {
		copy(s.row(y), s.row(y+n))
		copy(s.rowKnown(y), s.rowKnown(y+n))
		s.touch(y)
	}
	for y := max(b-n+1, a); y <= b; y++ {
		s.unknownRow(y)
	}
}

// shiftDown scrolls rows [a, b] down by n and marks vacated top rows unknown.
func (s *screen) shiftDown(a, b, n int) {
	for y := b; y >= a+n; y-- {
		copy(s.row(y), s.row(y-n))
		copy(s.rowKnown(y), s.rowKnown(y-n))
		s.touch(y)
	}
	for y := a; y < min(a+n, b+1); y++ {
		s.unknownRow(y)
	}
}

// unknownRow marks all cells in row y as unknown.
func (s *screen) unknownRow(y int) {
	s.touch(y)
	known := s.rowKnown(y)
	for x := range known {
		known[x] = false
	}
}

// deleteLines emits DL to delete n lines at row y.
func (s *screen) deleteLines(y, n int) {
	s.moveTo(0, y)
	s.out = append(s.out, csiN('M', n)...)
	s.shiftUp(y, s.h-1, n)
	s.xok = false
}

// insertLines emits IL to insert n lines at row y.
func (s *screen) insertLines(y, n int) {
	s.moveTo(0, y)
	s.out = append(s.out, csiN('L', n)...)
	s.shiftDown(y, s.h-1, n)
	s.xok = false
}

// scrollRegion scrolls rows [a, b] by n inside DECSTBM margins.
func (s *screen) scrollRegion(a, b, n int) {
	full := a == 0 && b == s.h-1
	if !full {
		s.out = append(s.out, "\x1b["...)
		s.out = append(num(s.out, a+1), ';')
		s.out = append(num(s.out, b+1), 'r')
		s.xok, s.yok = false, false
	}
	if n > 0 {
		s.moveTo(0, b)
		s.out = append(s.out, repeatByte('\n', n)...)
		s.shiftUp(a, b, n)
	} else {
		s.moveTo(0, a)
		for i := 0; i < -n; i++ {
			s.raw("\x1bM")
		}
		s.shiftDown(a, b, -n)
	}
	if !full {
		s.raw("\x1b[r")
		s.xok, s.yok = false, false
	}
}
