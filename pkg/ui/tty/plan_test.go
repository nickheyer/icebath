package tty

import (
	"math/rand/v2"
	"slices"
	"testing"
)

// showing returns a one-row screen that shows the cells, with the cursor at the start of the row, a plain pen and a known charset
func showing(row []Cell) *screen {
	s := newScreen(len(row), 1, newLinkTable())
	copy(s.cells, row)
	for i := range s.known {
		s.known[i] = true
	}
	s.xok, s.yok, s.penok, s.decok = true, true, true, true
	return s
}

// The cells as what the terminal should show, each written as text
func wanted(row []Cell) []want {
	out := make([]want, len(row))
	for i, c := range row {
		out[i] = want{Cell: c}
	}
	return out
}

// A row of letters in the plain style
func plainRow(text string) []Cell {
	row := make([]Cell, len(text))
	for i := range text {
		row[i] = Cell{Text: text[i : i+1], Width: 1}
	}
	return row
}

// Plans the row the screen should show next and writes it, answering the bytes written
func repaint(t *testing.T, s *screen, row []Cell) string {
	t.Helper()
	var pl planner
	target := wanted(row)
	plan, ok := pl.planRow(s, 0, target, stateOf(s))
	if !ok {
		t.Fatal("no plan for a row that changed")
	}
	s.out = s.out[:0]
	pl.emitRow(s, 0, target, plan)
	if !s.holds(0, target) {
		t.Fatalf("the screen does not show the row after %q", s.out)
	}
	return string(s.out)
}

func TestRowOfManyStylesKeepsFewPlansInHand(t *testing.T) {
	const w = 240
	before := make([]Cell, w)
	for x := range before {
		before[x] = Cell{Text: "▀", Width: 1, Style: Style{Fg: RGB(uint8(x), 40, 90), Bg: RGB(10, uint8(x), 60)}}
	}
	after := slices.Clone(before)
	after[0].Text, after[w-1].Text = "│", "│"
	s := showing(before)
	var pl planner
	target := wanted(after)
	plan, ok := pl.planRow(s, 0, target, stateOf(s))
	if !ok || len(plan.acts) != 2 {
		t.Fatalf("the plan has %d steps, want 2, a step for each changed cell", len(plan.acts))
	}
	for i := range pl.chunks {
		if n := len(pl.states[i]); n > 4 {
			t.Fatalf("%d plans are pending at chunk %d of %d, want a few regardless of the row's style count", n, i, len(pl.chunks))
		}
	}
	pl.emitRow(s, 0, target, plan)
	if !s.holds(0, target) {
		t.Fatal("the screen does not show the row after its plan")
	}
	if len(s.out) > 100 {
		t.Errorf("two cells that changed took %d bytes, want only those cells written: %q", len(s.out), s.out)
	}
}

func TestPlanWritesOnlyWhatChanged(t *testing.T) {
	for _, tc := range []struct{ name, before, after, out string }{
		{"one cell far along the row", "abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstXvwxyz", "\x1b[21GX"},
		{"one cell a few cells along, reached by writing those again", "abcdefgh", "abcXefgh", "abcX"},
		{"two cells with one that stays between them", "abcdefgh", "XbYdefgh", "XbY"},
		{"two cells far apart", "abcdefghijklmnopqrstuvwxyz", "XbcdefghijklmnopqrstuvwxyY", "X\x1b[26GY"},
		{"cells that turn blank", "abcdefghij", "ab      ij", "ab\x1b[6X"},
		{"the end of the row turning blank", "abcdefgh", "abc     ", "abc\x1b[K"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := repaint(t, showing(plainRow(tc.before)), plainRow(tc.after)); got != tc.out {
				t.Errorf("wrote %q, want %q", got, tc.out)
			}
		})
	}
}

// cheapest returns the lowest cost among all plans for the row. It covers every chunk in every way the chunk allows, using the chunks in pl
// from the last planRow call
func cheapest(pl *planner, s *screen, y int, row []want, in rowState) int {
	best := -1
	var walk func(i int, st rowState)
	walk = func(i int, st rowState) {
		if st.done || i == len(pl.chunks) {
			if best < 0 || st.cost < best {
				best = st.cost
			}
			return
		}
		pl.ways(s, y, row, i, 0, st, func(next rowState) { walk(i+1, next) })
	}
	in.cost, in.parent, in.done = 0, -1, false
	walk(0, in)
	return best
}

func TestPlanCostsNoMoreThanAnyOtherWayOfCoveringTheRow(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	styles := []Style{
		{}, {Fg: RGB(200, 10, 10)}, {Bg: RGB(10, 10, 200)}, {Fg: RGB(200, 10, 10), Bg: RGB(10, 10, 200)}, {Attrs: AttrBold}, {Fg: Basic(2)},
	}
	texts := []string{" ", " ", "a", "b", "▀", "é"}
	cell := func() Cell {
		return Cell{Text: texts[rng.IntN(len(texts))], Width: 1, Style: styles[rng.IntN(len(styles))]}
	}
	planned := 0
	for range 4000 {
		w, y := 3+rng.IntN(9), rng.IntN(3)
		s := newScreen(w, 3, newLinkTable())
		row := make([]Cell, w)
		for x := range row {
			row[x] = cell()
			s.row(y)[x] = row[x]
			s.rowKnown(y)[x] = rng.IntN(10) > 0
			if rng.IntN(3) == 0 {
				row[x] = cell()
			}
		}
		in := rowState{
			cur:   cursor{x: rng.IntN(w), y: rng.IntN(3), xok: rng.IntN(4) > 0, yok: rng.IntN(5) > 0},
			pen:   styles[rng.IntN(len(styles))],
			penok: rng.IntN(4) > 0,
			dec:   rng.IntN(4) == 0,
			decok: rng.IntN(4) > 0,
		}
		pl := planner{rep: rng.IntN(2) == 0}
		target := wanted(row)
		plan, ok := pl.planRow(s, y, target, in)
		if !ok || len(pl.chunks) > 9 {
			continue
		}
		planned++
		if least := cheapest(&pl, s, y, target, in); plan.cost != least {
			t.Fatalf("the plan of row %d costs %d and another way of covering it costs %d\nshown %+v\nwanted %+v\nfrom %+v", y, plan.cost,
				least, s.row(y), row, in)
		}
	}
	if planned < 2000 {
		t.Fatalf("only %d rows were planned, too few to tell", planned)
	}
}
