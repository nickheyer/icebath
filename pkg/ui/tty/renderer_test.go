package tty

import (
	"bytes"
	"io"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term/emu"
)

// drawn describes a single test cell with text and RGB colors (0 means terminal default).
type drawn struct {
	text   string
	fg, bg Color
}

// viewOf serializes a test grid into an ANSI view string.
func viewOf(grid [][]drawn) string {
	var b strings.Builder
	rgb := func(lead string, c Color) {
		if c == 0 {
			return
		}
		for _, part := range []string{lead, strconv.Itoa(int(c >> 16 & 0xff)), strconv.Itoa(int(c >> 8 & 0xff)), strconv.Itoa(int(c & 0xff))} {
			b.WriteByte(';')
			b.WriteString(part)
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
			b.WriteByte('m')
			b.WriteString(c.text)
		}
		b.WriteString("\x1b[m")
	}
	return b.String()
}

// differs returns a description of the first cell where em disagrees with grid, or "".
func differs(em *emu.Emulator, grid [][]drawn) string {
	for y, row := range grid {
		line, ok := em.Row(em.Base() + uint64(y))
		if !ok {
			return "emulator missing row " + strconv.Itoa(y)
		}
		for x, want := range row {
			got := line.Cells[x]
			text := got.Content
			if text == "" {
				text = " "
			}
			if text != want.text || ColorOf(got.Style.Fg) != want.fg || ColorOf(got.Style.Bg) != want.bg {
				return "cell (" + strconv.Itoa(x) + "," + strconv.Itoa(y) + ") = " + strconv.Quote(text) + " (" +
					strconv.FormatUint(uint64(ColorOf(got.Style.Fg)), 16) + " on " + strconv.FormatUint(uint64(ColorOf(got.Style.Bg)), 16) +
					"), want " + strconv.Quote(want.text) + " (" + strconv.FormatUint(uint64(want.fg), 16) + " on " +
					strconv.FormatUint(uint64(want.bg), 16) + ")"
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
	// plain generates standard cells; pictured generates unique-colored block cells.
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
	em := emu.New(w, h, emu.Options{})
	r := NewRenderer(em, w, h)
	// No probe replies arrive here, so frames paint after the handshake timeout expires.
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
			// Update both outer columns on every row.
			edge := drawn{text: "│", fg: RGB(uint8(step), 90, 200)}
			for y := range grid {
				grid[y][0], grid[y][w-1] = edge, edge
			}
		case 2:
			grid[rng.IntN(h)] = fresh(pictured)
		case 3:
			// Scroll rows upward and populate new bottom rows.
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
		if at := differs(em, grid); at != "" {
			t.Fatalf("frame %d: %s", step, at)
		}
	}
}

func TestRowsOfAPictureAreRepaintedInTimeThatGrowsWithThem(t *testing.T) {
	// Verify that updating edges on a full screen of unique-colored picture cells stays fast.
	const w, h, frames = 240, 60, 20
	rng := rand.New(rand.NewPCG(9, 2))
	grid := make([][]drawn, h)
	for y := range grid {
		grid[y] = make([]drawn, w)
		for x := range grid[y] {
			grid[y][x] = drawn{text: "▀", fg: RGB(uint8(rng.IntN(256)), uint8(x), uint8(y)), bg: RGB(uint8(x), uint8(rng.IntN(256)), uint8(y))}
		}
	}
	em := emu.New(w, h, emu.Options{})
	r := NewRenderer(em, w, h)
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
	if at := differs(em, grid); at != "" {
		t.Fatal(at)
	}
	if took := time.Since(began) / frames; took > 250*time.Millisecond {
		t.Errorf("repainting edge of %d picture rows took %v per frame", h, took)
	}
}

func TestReenterReappliesAltScreenAndMouseMode(t *testing.T) {
	var out bytes.Buffer
	em := emu.New(20, 4, emu.Options{})
	r := NewRenderer(io.MultiWriter(&out, em), 20, 4)
	v := tea.NewView("hello")
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	now := time.Unix(1000, 0)
	r.Render(v)
	r.Flush(now)
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	out.Reset()

	r.Reenter()
	r.Flush(now.Add(2 * handshakeLimit))
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, ansi.SetModeAltScreenSaveCursor) {
		t.Errorf("output after Reenter missing alt screen sequence: %q", got)
	}
	if !strings.Contains(got, ansi.SetModeMouseButtonEvent+ansi.SetModeMouseExtSgr) {
		t.Errorf("output after Reenter missing mouse mode sequence: %q", got)
	}
}
