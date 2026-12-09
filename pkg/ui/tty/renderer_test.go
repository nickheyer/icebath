package tty

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// drawn is one cell in a frame that a test draws: its text and its colors. A zero color means the terminal default color
type drawn struct {
	text   string
	fg, bg Color
}

// viewOf returns the frame as the text that a view passes to the renderer. Each cell resets the style and then sets its own colors
func viewOf(grid [][]drawn) string {
	var b strings.Builder
	rgb := func(lead string, c Color) {
		if c == 0 {
			return
		}
		for _, part := range []string{lead, strconv.Itoa(int(c >> 16 & 0xff)), strconv.Itoa(int(c >> 8 & 0xff)), strconv.Itoa(int(c & 0xff))} {
			b.WriteString(";" + part)
		}
	}
	for y, row := range grid {
		if y > 0 {
			b.WriteByte('\n')
		}
		for _, c := range row {
			b.WriteString("\x1b[0")
			rgb("38;2", c.fg)
			rgb("48;2", c.bg)
			b.WriteString("m" + c.text)
		}
		b.WriteString("\x1b[m")
	}
	return b.String()
}

// Where the terminal shows something other than the frame, empty when it shows the frame
func differs(emu *term.Emulator, grid [][]drawn) string {
	for y, row := range grid {
		line, ok := emu.Row(emu.Base() + uint64(y))
		if !ok {
			return "the terminal has no row " + strconv.Itoa(y)
		}
		for x, want := range row {
			got := line.Cells[x]
			text := got.Content
			if text == "" {
				text = " "
			}
			if text != want.text || ColorOf(got.Style.Fg) != want.fg || ColorOf(got.Style.Bg) != want.bg {
				return "the cell at " + strconv.Itoa(x) + "," + strconv.Itoa(y) + " shows " + strconv.Quote(text) + " in " +
					strconv.FormatUint(uint64(ColorOf(got.Style.Fg)), 16) + " on " + strconv.FormatUint(uint64(ColorOf(got.Style.Bg)), 16) +
					", want " + strconv.Quote(want.text) + " in " + strconv.FormatUint(uint64(want.fg), 16) + " on " +
					strconv.FormatUint(uint64(want.bg), 16)
			}
		}
	}
	return ""
}

func TestRendererBringsTheTerminalToEveryFrame(t *testing.T) {
	const w, h = 48, 12
	rng := rand.New(rand.NewPCG(3, 5))
	texts := []string{" ", " ", " ", "a", "b", "x", "▀", "▄", "▌", "│"}
	tones := []Color{0, 0, RGB(200, 30, 30), RGB(20, 40, 200)}
	// plain draws a cell of ordinary text in a few colors, and pictured draws a picture cell in random colors that other cells do not share
	plain := func() drawn {
		return drawn{text: texts[rng.IntN(len(texts))], fg: tones[rng.IntN(len(tones))], bg: tones[rng.IntN(len(tones))]}
	}
	pictured := func() drawn {
		return drawn{text: texts[6+rng.IntN(3)], fg: RGB(uint8(rng.IntN(256)), uint8(rng.IntN(256)), uint8(rng.IntN(256))),
			bg: RGB(uint8(rng.IntN(256)), uint8(rng.IntN(256)), uint8(rng.IntN(256)))}
	}
	fresh := func(cell func() drawn) []drawn {
		row := make([]drawn, w)
		for x := range row {
			row[x] = cell()
		}
		return row
	}
	grid := make([][]drawn, h)
	for y := range grid {
		grid[y] = fresh(plain)
	}
	emu := term.New(w, h, term.Options{})
	r := NewRenderer(emu, w, h)
	// The terminal answers nothing here, so frames are painted once the wait for its answers is over
	now := time.Unix(1000, 0)
	r.Render(tea.NewView(viewOf(grid)))
	r.Flush(now)
	for step := range 400 {
		switch step % 8 {
		case 0:
			for range 1 + rng.IntN(6) {
				grid[rng.IntN(h)][rng.IntN(w)] = plain()
			}
		case 1:
			// Both edges of every row change, like a turning ring around a window
			edge := drawn{text: "│", fg: RGB(uint8(step), 90, 200)}
			for y := range grid {
				grid[y][0], grid[y][w-1] = edge, edge
			}
		case 2:
			grid[rng.IntN(h)] = fresh(pictured)
		case 3:
			// The rows move up, new ones coming in at the bottom
			n := 1 + rng.IntN(3)
			grid = append(grid[n:], grid[:n]...)
			for y := h - n; y < h; y++ {
				grid[y] = fresh(plain)
			}
		case 4:
			grid[rng.IntN(h)][rng.IntN(w)] = pictured()
		case 5:
			n := 1 + rng.IntN(3)
			grid = append(grid[h-n:], grid[:h-n]...)
			for y := range n {
				grid[y] = fresh(pictured)
			}
		case 6:
			grid[rng.IntN(h)] = fresh(func() drawn { return drawn{text: " ", bg: tones[rng.IntN(len(tones))]} })
		case 7:
			y := rng.IntN(h)
			for x := rng.IntN(w); x < w; x++ {
				grid[y][x] = drawn{text: " "}
			}
		}
		r.Render(tea.NewView(viewOf(grid)))
		now = now.Add(2 * handshakeLimit)
		r.Flush(now)
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		if at := differs(emu, grid); at != "" {
			t.Fatalf("after frame %d %s", step, at)
		}
	}
}

func TestRowsOfAPictureAreRepaintedInTimeThatGrowsWithThem(t *testing.T) {
	// A wide window where every cell has distinct colors, like a picture drawn in cells, is repainted again and again for a change at its
	// edges. Planning all rows together takes only a small share of a frame
	const w, h, frames = 240, 60, 20
	rng := rand.New(rand.NewPCG(9, 2))
	grid := make([][]drawn, h)
	for y := range grid {
		grid[y] = make([]drawn, w)
		for x := range grid[y] {
			grid[y][x] = drawn{text: "▀", fg: RGB(uint8(rng.IntN(256)), uint8(x), uint8(y)), bg: RGB(uint8(x), uint8(rng.IntN(256)), uint8(y))}
		}
	}
	emu := term.New(w, h, term.Options{})
	r := NewRenderer(emu, w, h)
	now := time.Unix(1000, 0)
	r.Render(tea.NewView(viewOf(grid)))
	r.Flush(now)
	now = now.Add(2 * handshakeLimit)
	r.Flush(now)
	began := time.Now()
	for i := range frames {
		edge := drawn{text: "│", fg: RGB(uint8(i), 90, 200)}
		for y := range grid {
			grid[y][0], grid[y][w-1] = edge, edge
		}
		r.Render(tea.NewView(viewOf(grid)))
		now = now.Add(16 * time.Millisecond)
		r.Flush(now)
	}
	if at := differs(emu, grid); at != "" {
		t.Fatal(at)
	}
	if took := time.Since(began) / frames; took > 250*time.Millisecond {
		t.Errorf("a frame that changed the edges of %d picture rows took %v to repaint", h, took)
	}
}
