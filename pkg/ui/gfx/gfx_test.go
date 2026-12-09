package gfx

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/nickheyer/icebath/v2/pkg/pictures"
)

// Environment lookup over pairs of names and values
func envOf(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

// A clock that a test moves by hand
type testClock struct{ now time.Time }

func (c *testClock) add(d time.Duration) time.Time {
	c.now = c.now.Add(d)
	return c.now
}

// A terminal for the environment, with its answers stamped by the test clock and shared memory off (from alpha)
func fake(kv ...string) (*Terminal, *testClock) {
	c := &testClock{now: time.Unix(1_700_000_000, 0)}
	t := NewWith(envOf(kv...))
	t.clock = func() time.Time { return c.now }
	t.shm = false
	return t, c
}

// The text that a command writes to the terminal, empty for nil
func rawText(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		return ""
	}
	raw, ok := cmd().(tea.RawMsg)
	if !ok {
		t.Fatalf("command gives %T", cmd())
	}
	return raw.Msg.(string)
}

// A frame w by h pixels, ramping red across and green down (from alpha)
func ramp(w, h int) []byte {
	out := make([]byte, w*h*3)
	for y := range h {
		for x := range w {
			i := (y*w + x) * 3
			out[i], out[i+1], out[i+2] = byte(x*255/max(w-1, 1)), byte(y*255/max(h-1, 1)), 40
		}
	}
	return out
}

// A frame w by h pixels showing a lit scene with grain, which compresses like a rendered floor (from alpha)
func grainy(w, h int) []byte {
	out := make([]byte, w*h*3)
	seed := uint32(7)
	for y := range h {
		for x := range w {
			i := (y*w + x) * 3
			seed = seed*1664525 + 1013904223
			n := byte(seed >> 28)
			out[i], out[i+1], out[i+2] = byte(x*200/max(w-1, 1))+n, byte(y*160/max(h-1, 1))+n, 40+n
		}
	}
	return out
}

// Kitty graphics command with its control keys and payload
type gcmd struct {
	keys    map[string]string
	payload string
}

// Removes tmux passthrough wrapping, undoubling the escapes inside it (from alpha)
func untmux(s string) string {
	var b strings.Builder
	for {
		i := strings.Index(s, "\x1bPtmux;")
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		b.WriteString(s[:i])
		s = s[i+len("\x1bPtmux;"):]
		for len(s) > 0 {
			if s[0] == 0x1b && len(s) > 1 && s[1] == 0x1b {
				b.WriteByte(0x1b)
				s = s[2:]
				continue
			}
			if s[0] == 0x1b && len(s) > 1 && s[1] == '\\' {
				s = s[2:]
				break
			}
			b.WriteByte(s[0])
			s = s[1:]
		}
	}
}

// Every kitty graphics command in the text in order (from alpha)
func gcmds(out string) []gcmd {
	var cmds []gcmd
	for {
		i := strings.Index(out, "\x1b_G")
		if i < 0 {
			return cmds
		}
		j := strings.Index(out[i:], "\x1b\\")
		body := out[i+3 : i+j]
		ctrl, payload, _ := strings.Cut(body, ";")
		keys := map[string]string{}
		for _, kv := range strings.Split(ctrl, ",") {
			k, v, _ := strings.Cut(kv, "=")
			keys[k] = v
		}
		cmds = append(cmds, gcmd{keys, payload})
		out = out[i+j+2:]
	}
}

// The pixels in a direct kitty transmission, checking the chunk keys as konsole and kitty read them: the first chunk with its keys and the
// quiet the caller names, each later chunk with only its more flag, and every chunk but the last in whole base64 quads (from alpha)
func directPixels(t *testing.T, cmds []gcmd, quiet string) []byte {
	t.Helper()
	var payload strings.Builder
	for i, c := range cmds {
		if i == 0 {
			if c.keys["a"] != "T" || c.keys["t"] != "d" || c.keys["o"] != "z" || c.keys["q"] != quiet {
				t.Fatalf("first chunk keys %v", c.keys)
			}
			if len(cmds) > 1 && c.keys["m"] != "1" {
				t.Fatalf("first of %d chunks lacks m=1, keys %v", len(cmds), c.keys)
			}
		} else {
			want := "1"
			if i == len(cmds)-1 {
				want = "0"
			}
			if len(c.keys) != 1 || c.keys["m"] != want {
				t.Fatalf("chunk %d of %d keys %v", i, len(cmds), c.keys)
			}
		}
		if len(c.payload) > 4096 || (i < len(cmds)-1 && len(c.payload)%4 != 0) {
			t.Fatalf("chunk %d has %d base64 bytes", i, len(c.payload))
		}
		payload.WriteString(c.payload)
	}
	z, err := base64.StdEncoding.DecodeString(payload.String())
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zlib.NewReader(bytes.NewReader(z))
	if err != nil {
		t.Fatal(err)
	}
	px, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return px
}

// Transmission commands in an emit, leaving out deletes
func transmissions(cmds []gcmd) []gcmd {
	var out []gcmd
	for _, c := range cmds {
		if c.keys["a"] != "d" {
			out = append(out, c)
		}
	}
	return out
}

// Kitty answer to an image id
func kittyAnswer(id uint32, payload string) uv.KittyGraphicsEvent {
	return uv.KittyGraphicsEvent{Options: kitty.Options{ID: int(id)}, Payload: []byte(payload)}
}

// Decodes terminal bytes the way the program reads them
func decodeSeq(t *testing.T, seq string) uv.Event {
	t.Helper()
	var d uv.EventDecoder
	n, ev := d.Decode([]byte(seq))
	if n != len(seq) {
		t.Fatalf("decoded %d of %d bytes of %q", n, len(seq), seq)
	}
	return ev
}

// A terminal with the identity verified for kitty graphics and a measured cell (from alpha)
func kittyTerm(kv ...string) (*Terminal, *testClock) {
	term, c := fake(kv...)
	term.Update(kittyAnswer(queryID, "OK"))
	term.Update(uv.CellSizeEvent{Width: 10, Height: 20})
	return term, c
}

// A sixel terminal with the given color registers and largest image, and cells 10 by 20 (from alpha)
func sixelTerm(registers, gw, gh int) (*Terminal, *testClock) {
	term, c := fake("XTERM_VERSION", "XTerm(411)")
	term.Update(uv.PrimaryDeviceAttributesEvent{63, 4})
	term.Update(uv.CellSizeEvent{Width: 10, Height: 20})
	if registers > 0 {
		term.Update(uv.UnknownCsiEvent("\x1b[?1;0;" + strconv.Itoa(registers) + "S"))
	}
	if gw > 0 {
		term.Update(uv.UnknownCsiEvent("\x1b[?2;0;" + strconv.Itoa(gw) + ";" + strconv.Itoa(gh) + "S"))
	}
	return term, c
}

// A picture decoded from sixel text: its size, its palette, and each pixel's color with how often it was painted (from alpha)
type sixelImg struct {
	w, h    int
	palette map[int][3]int
	idx     []int
	hits    []int
}

// Decodes one sixel DCS, failing on anything out of shape (from alpha)
func decodeSixel(t *testing.T, dcs string) sixelImg {
	t.Helper()
	body, ok := strings.CutPrefix(dcs, "\x1bP0;1;q\"1;1;")
	if !ok || !strings.HasSuffix(body, "\x1b\\") {
		t.Fatalf("sixel framing %q", dcs[:min(len(dcs), 30)])
	}
	body = strings.TrimSuffix(body, "\x1b\\")
	num := func() int {
		i := 0
		for i < len(body) && body[i] >= '0' && body[i] <= '9' {
			i++
		}
		n, err := strconv.Atoi(body[:i])
		if err != nil {
			t.Fatalf("number at %q", body[:min(len(body), 10)])
		}
		body = body[i:]
		return n
	}
	img := sixelImg{palette: map[int][3]int{}}
	img.w = num()
	body = body[1:]
	img.h = num()
	img.idx, img.hits = make([]int, img.w*img.h), make([]int, img.w*img.h)
	x, y, col := 0, 0, -1
	put := func(bits byte, n int) {
		for range n {
			for b := range 6 {
				if bits&(1<<b) != 0 {
					if x >= img.w || y+b >= img.h || col < 0 {
						t.Fatalf("sixel paints %d,%d outside %dx%d", x, y+b, img.w, img.h)
					}
					img.idx[(y+b)*img.w+x] = col
					img.hits[(y+b)*img.w+x]++
				}
			}
			x++
		}
	}
	for len(body) > 0 {
		c := body[0]
		body = body[1:]
		switch {
		case c == '#':
			n := num()
			if strings.HasPrefix(body, ";2;") {
				body = body[3:]
				r := num()
				body = body[1:]
				g := num()
				body = body[1:]
				b := num()
				img.palette[n] = [3]int{r, g, b}
				continue
			}
			if _, ok := img.palette[n]; !ok {
				t.Fatalf("color %d used before it is defined", n)
			}
			col = n
		case c == '!':
			n := num()
			ch := body[0]
			body = body[1:]
			put(ch-63, n)
		case c == '$':
			x = 0
		case c == '-':
			x, y = 0, y+6
		case c >= 63 && c <= 126:
			put(c-63, 1)
		default:
			t.Fatalf("stray byte %q in sixel", c)
		}
	}
	return img
}

// A writer that the pictures write to from the workers laying them out, read by the test
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// PNG file of w by h pixels of one color
func pngOf(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// Waits until a picture laid out off the UI loop came ready past the count given
func waitLaid(t *testing.T, term *Terminal, past uint64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for term.Laid() <= past {
		if time.Now().After(deadline) {
			t.Fatal("the picture was never laid out")
		}
		time.Sleep(time.Millisecond)
	}
}

// The cells in rows drawn into a screen of w by h cells from the cell x, y, as the window manager composes a card's rows: a screen that
// measures by grapheme, so a kitty image cell and its marks are one cell
func linesOf(rows []string, x, y, w, h int) []uv.Line {
	scr := uv.ScreenBuffer{RenderBuffer: uv.NewRenderBuffer(w, h), Method: ansi.GraphemeWidth}
	for i, row := range rows {
		uv.NewStyledString(row).Draw(scr, uv.Rect(x, y+i, w-x, 1))
	}
	return scr.Lines
}

// The terminal is named by its environment, with leaked variables from a parent terminal losing to fresher ones, and asked what its
// traits allow, device attributes last, nothing through tmux or GNU screen (alpha's cases, plus GNU screen and the names the notifications
// read)
func TestTheTerminalIsNamedAndAsked(t *testing.T) {
	const da1 = "\x1b[c"
	for _, c := range []struct {
		env   []string
		name  string
		probe string
	}{
		{[]string{"KITTY_WINDOW_ID", "1", "TERM", "xterm-kitty"}, "kitty", kittyQuery + sizeQueries + da1},
		{[]string{"KITTY_WINDOW_ID", "4", "TERM", "xterm-256color"}, "kitty", kittyQuery + sizeQueries + da1},
		{[]string{"GHOSTTY_RESOURCES_DIR", "/usr/share/ghostty", "TERM", "xterm-256color"}, "ghostty", kittyQuery + sizeQueries + da1},
		{[]string{"TERM", "xterm-ghostty"}, "ghostty", kittyQuery + sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "WezTerm", "TERM", "xterm-256color"}, "wezterm", kittyQuery + sizeQueries + sixelQueries + da1},
		{[]string{"WEZTERM_PANE", "3", "TERM", "xterm-256color"}, "wezterm", kittyQuery + sizeQueries + sixelQueries + da1},
		{[]string{"KONSOLE_VERSION", "260801", "TERM", "xterm-256color"}, "konsole", kittyQuery + sizeQueries + sixelQueries + da1},
		{[]string{"TERM_PROGRAM", "rio"}, "rio", kittyQuery + sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "vscode", "TERM", "xterm-256color"}, "vscode", sizeQueries + sixelQueries + da1},
		{[]string{"TERM_PROGRAM", "iTerm.app"}, "iterm", sizeQueries + da1},
		{[]string{"LC_TERMINAL", "iTerm2", "TERM", "xterm-256color"}, "iterm", sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "mintty"}, "mintty", sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "Hyper"}, "hyper", sizeQueries + da1},
		{[]string{"TERM", "foot-extra"}, "foot", sizeQueries + sixelQueries + da1},
		{[]string{"XTERM_VERSION", "XTerm(411)", "TERM", "xterm"}, "xterm", sizeQueries + sixelQueries + da1},
		{[]string{"TERM", "mlterm"}, "mlterm", sizeQueries + sixelQueries + da1},
		{[]string{"ALACRITTY_WINDOW_ID", "9", "TERM", "xterm-256color"}, "alacritty", sizeQueries},
		{[]string{"TERM", "linux"}, "linux", sizeQueries},
		{[]string{"TERM", "St-256color"}, "st-256color", sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "WarpTerminal", "TERM", "xterm-256color"}, "warp", sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "Apple_Terminal"}, "apple", sizeQueries + da1},
		{[]string{"VTE_VERSION", "7600", "TERM", "xterm-256color"}, "vte", sizeQueries + da1},
		{[]string{"TERM_PROGRAM", "vscode", "KONSOLE_VERSION", "260801", "TERM", "xterm-256color"}, "konsole", kittyQuery + sizeQueries + sixelQueries + da1},
		{[]string{"KITTY_WINDOW_ID", "2", "TERM_PROGRAM", "WezTerm", "TERM", "xterm-256color"}, "wezterm", kittyQuery + sizeQueries + sixelQueries + da1},
		{[]string{"KONSOLE_VERSION", "260801", "TERM", "xterm-kitty"}, "kitty", kittyQuery + sizeQueries + da1},
		{[]string{"KITTY_WINDOW_ID", "1", "TMUX", "/tmp/tmux-1000/default,1,0", "TERM", "tmux-256color"}, "kitty", ""},
		{[]string{"TERM", "xterm-kitty", "STY", "1234.pts-0.host"}, "kitty", ""},
	} {
		term, _ := fake(c.env...)
		if term.Program() != c.name {
			t.Errorf("%v named %q, want %q", c.env, term.Program(), c.name)
		}
		if got := rawText(t, term.Probe()); got != c.probe {
			t.Errorf("%v probes %q, want %q", c.env, got, c.probe)
		}
	}
	if kittyQuery != "\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\" || sizeQueries != "\x1b[16t\x1b[14t" || sixelQueries != "\x1b[?1;1;0S\x1b[?2;1;0S" {
		t.Fatal("query text changed")
	}
}

// The way pictures are drawn for each value of the setting, from what the terminal is named and what it answered to the probe. A way the
// terminal does not draw falls to text blocks and says why
func TestThePickFromIdentityAndAnswers(t *testing.T) {
	answered := func(term *Terminal, answers ...tea.Msg) *Terminal {
		for _, a := range answers {
			term.Update(a)
		}
		return term
	}
	kittyOK, cell := kittyAnswer(queryID, "OK"), uv.CellSizeEvent{Width: 10, Height: 20}
	sixelDA := uv.PrimaryDeviceAttributesEvent{63, 4}
	terminals := map[string]func() *Terminal{
		"kitty":         func() *Terminal { t, _ := fake("TERM", "xterm-kitty"); return answered(t, kittyOK, cell) },
		"kitty unasked": func() *Terminal { t, _ := fake("TERM", "xterm-kitty"); return t },
		"konsole":       func() *Terminal { t, _ := fake("KONSOLE_VERSION", "1"); return answered(t, kittyOK, cell, sixelDA) },
		"xterm":         func() *Terminal { t, _ := fake("XTERM_VERSION", "XTerm(411)"); return answered(t, sixelDA, cell) },
		"xterm no cell": func() *Terminal { t, _ := fake("XTERM_VERSION", "XTerm(411)"); return answered(t, sixelDA) },
		"iterm":         func() *Terminal { t, _ := fake("TERM_PROGRAM", "iTerm.app"); return t },
		"wezterm":       func() *Terminal { t, _ := fake("TERM_PROGRAM", "WezTerm"); return t },
		"kitty in tmux": func() *Terminal { t, _ := fake("KITTY_WINDOW_ID", "1", "TMUX", "x", "TERM", "tmux-256color"); return t },
		"xterm in tmux": func() *Terminal {
			t, _ := fake("XTERM_VERSION", "1", "TMUX", "x")
			return answered(t, sixelDA, cell, kittyOK)
		},
		"screen": func() *Terminal {
			t, _ := fake("TERM", "xterm-kitty", "STY", "1.pts")
			return answered(t, kittyOK, cell, sixelDA)
		},
		"alacritty": func() *Terminal {
			t, _ := fake("TERM", "alacritty")
			return answered(t, uv.PrimaryDeviceAttributesEvent{62, 22}, cell)
		},
	}
	const off = Protocol(-1)
	for _, c := range []struct {
		terminal string
		mode     string
		want     Protocol
	}{
		{"kitty", pictures.Auto, KittyCells}, {"kitty", pictures.Kitty, KittyCells}, {"kitty", pictures.Sixel, None},
		{"kitty", pictures.ITerm, None}, {"kitty", pictures.Blocks, None}, {"kitty", pictures.Off, off},
		{"kitty unasked", pictures.Auto, None}, {"kitty unasked", pictures.Kitty, None},
		{"konsole", pictures.Auto, KittyPlaced}, {"konsole", pictures.Kitty, KittyPlaced}, {"konsole", pictures.Sixel, Sixel},
		{"xterm", pictures.Auto, Sixel}, {"xterm", pictures.Sixel, Sixel}, {"xterm", pictures.Kitty, None},
		{"xterm no cell", pictures.Sixel, None},
		{"iterm", pictures.Auto, ITerm}, {"iterm", pictures.ITerm, ITerm}, {"iterm", pictures.Kitty, None},
		{"wezterm", pictures.Auto, None}, {"wezterm", pictures.ITerm, ITerm},
		{"kitty in tmux", pictures.Auto, KittyCells}, {"kitty in tmux", pictures.ITerm, None},
		{"xterm in tmux", pictures.Auto, None}, {"xterm in tmux", pictures.Sixel, None},
		{"screen", pictures.Auto, None}, {"screen", pictures.Kitty, None}, {"screen", pictures.Off, off},
		{"alacritty", pictures.Auto, None}, {"alacritty", pictures.Sixel, None}, {"alacritty", "hologram", None},
	} {
		pick := terminals[c.terminal]().Pick(c.mode)
		got := pick.Protocol
		if pick.Off {
			got = off
		}
		if got != c.want || pick.Why == "" || !strings.HasSuffix(pick.Why, ".") {
			t.Errorf("%s set to %s draws %v (%q), want %v", c.terminal, c.mode, got, pick.Why, c.want)
		}
	}
}

// Kitty's bytes: alpha's chunks of whole base64 quads with the keys on the first only. A picture in kitty cells goes out once in RGBA
// pixels at the size of its cell box, quiet except for errors, and its rows are the kitty image cells naming it in their color
func TestKittyBytes(t *testing.T) {
	term, c := kittyTerm("KONSOLE_VERSION", "1")
	s := term.NewSurface(KittyPlaced)
	px := grainy(300, 200)
	cmds := transmissions(gcmds(s.Emit(s.Pack(px, 300, 200, 30, 10), 0, 0, c.now)))
	if len(cmds) < 3 {
		t.Fatalf("%d chunks for a grainy frame", len(cmds))
	}
	if got := directPixels(t, cmds, "0"); !bytes.Equal(got, px) {
		t.Fatal("pixels did not survive the chunks")
	}
	kit, _ := kittyTerm("TERM", "xterm-kitty")
	out := &lockedBuffer{}
	kit.Writing(out, nil)
	red := color.NRGBA{R: 200, G: 10, B: 30, A: 255}
	picture := kit.Picture(pngOf(t, 30, 20, red))
	if kit.Picture(pngOf(t, 30, 20, red)) != picture {
		t.Fatal("the same bytes made two pictures")
	}
	if _, ready := picture.Rows(10, 5, nil); ready {
		t.Fatal("a picture was ready before it was laid out")
	}
	waitLaid(t, kit, 0)
	rows, ready := picture.Rows(10, 5, nil)
	if !ready || len(rows) != 1 {
		t.Fatalf("%d rows, ready %v, want the one row of 30 by 20 pixels in cells of 10 by 20", len(rows), ready)
	}
	sent := transmissions(gcmds(out.String()))
	if len(sent) == 0 {
		t.Fatal("the picture was never sent to kitty")
	}
	keys := sent[0].keys
	if keys["U"] != "1" || keys["f"] != "32" || keys["s"] != "30" || keys["v"] != "20" || keys["c"] != "3" || keys["r"] != "1" {
		t.Fatalf("transmission keys %v", keys)
	}
	pixels := directPixels(t, sent, "1")
	if len(pixels) != 30*20*4 || pixels[0] != red.R || pixels[1] != red.G || pixels[2] != red.B || pixels[3] != 255 {
		t.Fatalf("%d bytes of pixels, the first %v", len(pixels), pixels[:min(len(pixels), 4)])
	}
	id, err := strconv.ParseUint(keys["i"], 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	if want := imageCells(uint32(id), 3, 1)[0]; rows[0] != want {
		t.Fatalf("row %q, want %q", rows[0], want)
	}
	cells := linesOf(rows, 0, 0, 6, 1)[0]
	pictured := 0
	for i := range cells {
		if Pictured(&cells[i]) {
			pictured++
		}
	}
	if got, ok := idOf(&cells[0]); !ok || got != uint32(id)&0xffffff || pictured != 3 {
		t.Fatalf("image cells name %d, want %d, %d of them, want 3", got, id, pictured)
	}
	if placed := kit.Pictures(kit.Scan(linesOf(rows, 0, 0, 6, 1))).Placed; len(placed) != 0 {
		t.Fatalf("kitty cells placed by position: %v", placed)
	}
	kit.Release()
	if !strings.Contains(out.String(), "\x1b_Ga=d,d=I,i="+keys["i"]+",q=2\x1b\\") {
		t.Fatal("the image was not deleted when the window was left")
	}
}

// TestSixelBytes checks Sixel's bytes: alpha's images that cover the box at the native cell size from the cursor, with the cursor staying
// beside them, a palette from the picture's own colors and its bands, and tiles that stay within the terminal's image size limit
func TestSixelBytes(t *testing.T) {
	term, c := sixelTerm(0, 0, 0)
	s := term.NewSurface(term.Protocol())
	out := s.Emit(s.Pack(ramp(13, 7), 13, 7, 2, 1), 3, 2, c.now)
	pre, suf := "\x1b7\x1b[?8452h\x1b[3;4H", "\x1b[?8452l\x1b8"
	if !strings.HasPrefix(out, pre) || !strings.HasSuffix(out, suf) {
		t.Fatalf("sixel placement %q", out[:min(len(out), 40)])
	}
	dcs := strings.TrimSuffix(strings.TrimPrefix(out, pre), suf)
	if !strings.HasPrefix(dcs, "\x1bP0;1;q\"1;1;20;20#0;2;0;0;0#1;2;0;0;20") {
		t.Fatalf("sixel head %q", dcs[:40])
	}
	img := decodeSixel(t, dcs)
	if img.w != 20 || img.h != 20 || len(img.palette) != 216 || strings.Count(dcs, "-") != 3 {
		t.Fatalf("sixel %dx%d with %d colors and %d band breaks", img.w, img.h, len(img.palette), strings.Count(dcs, "-"))
	}
	if rel := s.Release(); rel != "\x1b7\x1b[0m\x1b[3;4H  \x1b8" {
		t.Fatalf("release %q", rel)
	}
	// Red over blue, four pixels across and six down: a palette with both colors, and one band for each
	pixels := make([]byte, 4*6*4)
	for i := 0; i < len(pixels); i += 4 {
		if i < len(pixels)/2 {
			pixels[i], pixels[i+3] = 255, 255
		} else {
			pixels[i+2], pixels[i+3] = 255, 255
		}
	}
	tiles := sixelTiles(pixels, 4, 6, 4, 6, 0, 0, 0)
	if want := "\x1bP0;1;q\"1;1;4;6#0;2;0;0;100#1;2;100;0;0#0!4w$#1!4F\x1b\\"; len(tiles) != 1 || string(tiles[0].data) != want {
		t.Fatalf("sixel of two colors %v, want %q", tiles, want)
	}
	// Twenty pixels across in cells of ten where the terminal takes ten: two tiles, at the first and the second cell
	wide := make([]byte, 20*6*4)
	for i := 3; i < len(wide); i += 4 {
		wide[i] = 255
	}
	tiles = sixelTiles(wide, 20, 6, 10, 6, 0, 10, 0)
	if len(tiles) != 2 || tiles[0].col != 0 || tiles[1].col != 1 || !strings.Contains(string(tiles[1].data), "\"1;1;10;6") {
		t.Fatalf("tiles %v", tiles)
	}
}

// iTerm2's bytes: alpha's PNG scaled over the box in cells, leaving the cursor where it was. Past the 1,048,576 bytes iTerm2 takes in one
// sequence, the multipart form of iTerm2 3.5, each part within that
func TestITermBytes(t *testing.T) {
	term, c := fake("TERM_PROGRAM", "iTerm.app")
	s := term.NewSurface(term.Protocol())
	px := grainy(37, 23)
	out := s.Emit(s.Pack(px, 37, 23, 9, 4), 2, 5, c.now)
	pre := "\x1b7\x1b[6;3H\x1b]1337;File=inline=1;size="
	if !strings.HasPrefix(out, pre) || !strings.HasSuffix(out, "\a\x1b8") {
		t.Fatalf("iterm %q", out[:min(len(out), 60)])
	}
	head, data, ok := strings.Cut(strings.TrimPrefix(out, pre), ":")
	size, rest, _ := strings.Cut(head, ";")
	if !ok || rest != "width=9;height=4;preserveAspectRatio=0;doNotMoveCursor=1" {
		t.Fatalf("iterm arguments %q", head)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(data, "\a\x1b8"))
	if err != nil || strconv.Itoa(len(raw)) != size {
		t.Fatalf("png of %d bytes announced as %s, %v", len(raw), size, err)
	}
	if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7}, 300_000)
	seq := string(itermSeq(large, 10, 5))
	opening := "\x1b]1337;MultipartFile=inline=1;size=" + strconv.Itoa(len(large)) + ";width=10;height=5;preserveAspectRatio=0;doNotMoveCursor=1\a"
	if !strings.HasPrefix(seq, opening) || !strings.HasSuffix(seq, "\x1b]1337;FileEnd\a") {
		t.Fatalf("multipart %q ... %q", seq[:min(len(seq), 80)], seq[max(len(seq)-20, 0):])
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(seq, opening), "\x1b]1337;FileEnd\a"), "\a")
	var joined strings.Builder
	for _, part := range parts[:len(parts)-1] {
		body, ok := strings.CutPrefix(part, "\x1b]1337;FilePart=")
		if !ok || len(part)+1 > itermLimit {
			t.Fatalf("part of %d bytes %q", len(part), part[:min(len(part), 30)])
		}
		joined.WriteString(body)
	}
	if len(parts) < 3 {
		t.Fatalf("%d parts for %d bytes", len(parts)-1, len(large))
	}
	if back, err := base64.StdEncoding.DecodeString(joined.String()); err != nil || !bytes.Equal(back, large) {
		t.Fatalf("the parts make %d bytes back, %v", len(back), err)
	}
}

// A picture drawn by position: its rows are blank cells marked for it, found back where the frame shows them and drawn there in whole
// bands of sixel. A cell that anything covers keeps sixel from drawing it
func TestThePictureIsPlacedWhereItsCellsSurvived(t *testing.T) {
	term, _ := sixelTerm(0, 0, 0)
	out := &lockedBuffer{}
	term.Writing(out, nil)
	picture := term.Picture(pngOf(t, 30, 20, color.NRGBA{G: 180, A: 255}))
	picture.Rows(10, 5, color.Black)
	waitLaid(t, term, 0)
	rows, ready := picture.Rows(10, 5, color.Black)
	if !ready || len(rows) != 1 {
		t.Fatalf("%d rows, ready %v", len(rows), ready)
	}
	lines := linesOf(rows, 2, 1, 12, 3)
	placed := term.Pictures(term.Scan(lines)).Placed
	if len(placed) != 1 || placed[0].X != 2 || placed[0].Y != 1 || placed[0].W != 3 || placed[0].H != 1 {
		t.Fatalf("placed %+v", placed)
	}
	if drawn := string(placed[0].Draw(nil)); !strings.Contains(drawn, "\x1b[2;3H\x1bP0;1;q\"1;1;30;18") {
		t.Fatalf("drawn %q", drawn)
	}
	lines[1][3] = uv.Cell{Content: "x", Width: 1}
	if placed := term.Pictures(term.Scan(lines)).Placed; len(placed) != 0 {
		t.Fatalf("a covered picture is placed at %+v", placed)
	}
	blocks := term.Picture(pngOf(t, 30, 20, color.NRGBA{B: 180, A: 255}))
	blocks.Draw(pictures.Blocks)
	before := term.Laid()
	blocks.Rows(10, 5, color.Black)
	waitLaid(t, term, before)
	if rows, ready := blocks.Rows(10, 5, color.Black); !ready || len(rows) != 1 || !strings.Contains(rows[0], ";48;2;0;0;") {
		t.Fatalf("blocks %q, ready %v", rows, ready)
	}
}

// Under tmux kitty cells come from identity and every escape goes through passthrough one sequence at a time. Nothing else is offered
// there (from alpha)
func TestTmuxWrapping(t *testing.T) {
	term, c := fake("KITTY_WINDOW_ID", "1", "TMUX", "/tmp/tmux-1000/default,1,0", "TERM", "tmux-256color")
	if term.Protocol() != KittyCells || term.Probe() != nil || term.Measure() != nil {
		t.Fatalf("tmux under kitty draws %s", term.Protocol())
	}
	s := term.NewSurface(KittyCells)
	px := grainy(200, 100)
	out := s.Emit(s.Pack(px, 200, 100, 20, 5), 0, 0, c.now)
	if !strings.HasPrefix(out, "\x1bPtmux;\x1b\x1b_G") || !strings.HasSuffix(out, "\x1b\x1b\\\x1b\\") {
		t.Fatalf("wrap %q", out[:40])
	}
	seqs := strings.Count(out, "\x1bPtmux;")
	cmds := gcmds(untmux(out))
	if seqs != len(cmds) || seqs < 2 {
		t.Fatalf("%d passthrough sequences for %d commands", seqs, len(cmds))
	}
	if got := directPixels(t, cmds, "0"); !bytes.Equal(got, px) {
		t.Fatal("pixels did not survive tmux wrapping")
	}
	for _, env := range [][]string{{"XTERM_VERSION", "1", "TMUX", "x"}, {"KONSOLE_VERSION", "1", "TMUX", "x"}, {"TERM_PROGRAM", "vscode", "TMUX", "x"}} {
		other, _ := fake(env...)
		other.Update(uv.PrimaryDeviceAttributesEvent{4})
		other.Update(uv.CellSizeEvent{Width: 8, Height: 16})
		other.Update(kittyAnswer(queryID, "OK"))
		if other.Protocol() != None || other.Guess() != None {
			t.Fatalf("%v under tmux offers %s and guesses %s", env, other.Protocol(), other.Guess())
		}
	}
}

// Answers reach the terminal the way the program decodes them: kitty's OK verifies kitty, and device attributes listing 4 with a cell
// report verify sixel (from alpha)
func TestAnswersAsDecoded(t *testing.T) {
	kon, _ := fake("KONSOLE_VERSION", "260801")
	if kon.Update(decodeSeq(t, "\x1b_Gi=31;EINVAL:bad\x1b\\")) || kon.Protocol() != None {
		t.Fatal("an error answer verified kitty graphics")
	}
	if !kon.Update(decodeSeq(t, "\x1b_Gi=31;OK\x1b\\")) || kon.Protocol() != KittyPlaced {
		t.Fatalf("konsole draws %s after the OK", kon.Protocol())
	}
	xt, _ := fake("XTERM_VERSION", "XTerm(411)")
	xt.Update(decodeSeq(t, "\x1b[?63;1;2;4;6;9;15;22c"))
	if xt.Protocol() != None {
		t.Fatal("sixel offered before the cell size is known")
	}
	if !xt.Update(decodeSeq(t, "\x1b[6;20;10t")) || xt.Protocol() != Sixel {
		t.Fatalf("xterm draws %s after the cell report", xt.Protocol())
	}
	for _, seq := range []string{"\x1b[?1;0;16S", "\x1b[?2;0;1000;800S"} {
		xt.Update(decodeSeq(t, seq))
	}
	if r, w, h := xt.sixelLimits(); r != 16 || w != 1000 || h != 800 {
		t.Fatalf("limits %d registers %dx%d", r, w, h)
	}
}
