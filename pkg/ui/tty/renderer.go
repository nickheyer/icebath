package tty

import (
	"io"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// handshakeLimit is how long the first paint waits for the terminal to answer the handshake before it paints with the capabilities known
// so far
const handshakeLimit = time.Second

// Shortest wait for a width probe before its cells are painted provisionally, raised to four round trips once measured
const probeFloor = 250 * time.Millisecond

// Width probe or capability probe awaiting its cursor report
type probe struct {
	key    probeKey
	x, y   int
	what   int
	sentAt time.Time
}

// probeWidth, probeREP, probeSized and probeForeign identify the question that a cursor report answers
const (
	probeWidth = iota
	probeREP
	probeSized
	probeForeign
)

// Renderer turns views into terminal bytes for one terminal, measuring the widths it draws before trusting them.
type Renderer struct {
	// Held by whoever writes to the terminal from before it works out its bytes until they are written, so no two writes mix and a hold
	// waits for the frame on its way out. Taken before mu, never after it
	writing sync.Mutex
	mu      sync.Mutex
	out     io.Writer

	parse  *parser
	scr    *screen
	pl     planner
	widths *widths
	frame  Frame
	tgt    []want
	prev   []want
	// settled marks each row with a complete target built from the current frame row, with every width known and no cell written blind.
	// retarget makes the next frame build every row again, and tty sets it after it learns or forgets a width. synced reports whether the
	// terminal shows every row the way its target wants after the last paint
	settled  []bool
	retarget bool
	synced   bool
	// undone is the byte sequence that undoes the current session. Flush builds it after each frame and passes a copy to the guard when it
	// changes
	undone []byte

	view       *tea.View
	content    string
	direct     bool
	directSeq  uint64
	directPrev []uv.Line
	parsed     bool
	shown      *modes
	w, h       int
	profile    colorprofile.Profile
	entered    bool
	repaint    bool
	visibleCur bool
	// erased reports whether tty erased the whole screen since the last frame that the terminal accepted. The FrameStat for the next
	// accepted frame reports it in Erased
	erased bool

	shaking        bool
	shakeAt        time.Time
	answered       bool
	silent         bool
	syncOK         bool
	unsetGraphemes bool
	rtt            time.Duration

	probes []probe
	da1    []bool
	pass   []byte

	wake      chan struct{}
	flush     []byte
	err       error
	held      bool
	awaitView bool
	// Mirror of awaitView the event loop reads without the lock
	waiting   atomic.Bool
	restore   []byte
	onRestore func([]byte)
	// Failed writes since the last one the terminal took
	fails int
	// Told once when the writes failed often enough in a row for the terminal to count as gone
	onDead func(error)
	// onFrame receives the timing for every frame written. It is nil when no listener measures frames
	onFrame func(FrameStat)
	// viewTook is the time that the model took to build the view that waits for the next write
	viewTook time.Duration

	// pics are the pictures the view shows by screen position. next stores the pictures given for the view being composed, which take
	// effect with it once given is set. drawn lists the pictures on the terminal's screen, and work is the frame's plan for them.
	pics, next Pictures
	given      bool
	drawn      []Picture
	work       pictureWork
	// swapped marks the frame rows with kitty cells, which are built again when the swaps change
	swapped []bool
	// forget returns the bytes that delete the images the pictures gave the terminal, written when the session is given back. sweep returns
	// the bytes that delete them without knowing them, which the guard writes if the program dies. Either is nil when unset.
	forget func() []byte
	sweep  func() string
}

// Show takes the pictures that the view being composed shows by screen position. They take effect with that view, so a frame never draws
// them over another view's cells.
func (r *Renderer) Show(pics Pictures) {
	r.mu.Lock()
	r.next, r.given = pics, true
	r.mu.Unlock()
}

// install takes the pictures given for the view that takes effect. Kitty cell rows are built again once the colors that move their frames
// changed. Called with the lock held.
func (r *Renderer) install() {
	if !r.given {
		return
	}
	if !maps.Equal(r.pics.Swaps, r.next.Swaps) {
		for y, cells := range r.swapped {
			if cells && y < len(r.parse.changed) {
				r.parse.changed[y] = true
			}
		}
	}
	r.pics, r.next, r.given = r.next, Pictures{}, false
}

// Renderer writing to the terminal, sized w by h
func NewRenderer(out io.Writer, w, h int) *Renderer {
	links := newLinkTable()
	r := &Renderer{out: out, parse: newParser(links), widths: newWidths(), w: w, h: h,
		profile: colorprofile.TrueColor, wake: make(chan struct{}, 1), rtt: -1}
	r.scr = newScreen(w, h, links)
	return r
}

// Signals the frame loop that there is something to write
func (r *Renderer) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Render takes the view to show next. A later view replaces any earlier view that the renderer has not drawn
func (r *Renderer) Render(v tea.View) { r.render(v, 0) }

// render takes the view to show next with the time the model took to build it.
func (r *Renderer) render(v tea.View, took time.Duration) {
	r.mu.Lock()
	r.view = &v
	r.viewTook = took
	r.awaitView = false
	r.waiting.Store(false)
	if r.direct || v.Content != r.content {
		r.direct, r.directPrev, r.directSeq = false, nil, 0
		r.content, r.parsed = v.Content, false
	}
	r.install()
	r.mu.Unlock()
	r.poke()
}

// renderCells takes a pre-composed uv.Line cell grid directly without serializing/parsing ANSI strings.
func (r *Renderer) renderCells(v tea.View, lines []uv.Line, seq uint64, took time.Duration) {
	r.mu.Lock()
	r.view = &v
	r.viewTook = took
	r.awaitView = false
	r.waiting.Store(false)
	if !r.direct || !r.parsed || r.directSeq != seq || r.frame.W != r.w || r.frame.H != r.h {
		if !r.direct {
			r.parse.forget()
		}
		r.parse.fill(&r.frame, lines, &r.directPrev, r.w, r.h)
		r.direct = true
		r.directSeq = seq
		r.content = ""
		r.parsed = true
	}
	r.install()
	r.mu.Unlock()
	r.poke()
}

// awaiting reports whether the renderer has no view that it may draw, for example after a resize, so the host composes the next view at
// once. It reads an atomic copy without the lock, because a write to a slow terminal may keep the lock for a while
func (r *Renderer) awaiting() bool { return r.waiting.Load() }

// Takes bytes another writer meant for the terminal, written ahead of the next frame, noting the queries among them
func (r *Renderer) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.pass = append(r.pass, p...)
	r.noteQueries(p)
	r.mu.Unlock()
	r.poke()
	return len(p), nil
}

// Adds the cursor and device attribute queries of foreign bytes to the reply queues in the order the terminal answers
func (r *Renderer) noteQueries(p []byte) {
	for i := 0; i+2 < len(p); i++ {
		if p[i] != 0x1b || p[i+1] != '[' {
			continue
		}
		j := i + 2
		for j < len(p) && (p[j] >= '0' && p[j] <= '9' || p[j] == ';' || p[j] == '?') {
			j++
		}
		if j >= len(p) {
			return
		}
		body := string(p[i+2 : j])
		switch {
		case p[j] == 'n' && (body == "6" || body == "?6"):
			r.probes = append(r.probes, probe{what: probeForeign})
		case p[j] == 'c' && (body == "" || body == "0"):
			r.da1 = append(r.da1, false)
		}
	}
}

// SetProfile sets the color profile for mapping cell colors
func (r *Renderer) SetProfile(p colorprofile.Profile) {
	r.mu.Lock()
	if p != r.profile {
		r.profile = p
		r.parse.profile = p
		clear(r.parse.colors)
		r.parse.forget()
		r.parsed = false
	}
	r.mu.Unlock()
	r.poke()
}

// Resize takes a new terminal size, repainting everything at the next frame. The last view's pictures lie where the old size put them,
// so none is drawn until a view at the new size gives its own pictures.
func (r *Renderer) Resize(w, h int) {
	r.mu.Lock()
	if w != r.w || h != r.h {
		r.w, r.h = w, h
		r.scr.resize(w, h)
		r.prev = nil
		r.parsed = false
		r.awaitView = true
		r.waiting.Store(true)
		r.pics = Pictures{}
	}
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Hold stops writing frames until Unhold, while another program uses the terminal. Hold waits until a frame on its way to the terminal is
// written in full, so no part of that frame follows after the hold starts
func (r *Renderer) Hold() {
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	r.held = true
	r.mu.Unlock()
}

// Lets frames flow again, the session entered again at the next write
func (r *Renderer) Unhold() {
	r.mu.Lock()
	r.held = false
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Clears the terminal and repaints the whole frame at the next write
func (r *Renderer) Clear() {
	r.mu.Lock()
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Reply takes a terminal answer and reports whether the answer belongs to a query that tty sent. The filter keeps such answers from the
// model
func (r *Renderer) Reply(msg tea.Msg) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch m := msg.(type) {
	case tea.CursorPositionMsg:
		return r.cursorReport(m.X, m.Y)
	case tea.ModeReportMsg:
		switch m.Mode {
		case ansi.ModeSynchronizedOutput:
			r.syncOK = m.Value == ansi.ModeSet || m.Value == ansi.ModeReset
			r.heard()
			return true
		case ansi.ModeUnicodeCore:
			r.unsetGraphemes = m.Value == ansi.ModeReset
			r.heard()
			return true
		}
	case uv.PrimaryDeviceAttributesEvent:
		return r.deviceAttributes()
	}
	return false
}

// Notes that the terminal answers, a silent one measured from then on and painted again
func (r *Renderer) heard() {
	r.answered = true
	if r.silent {
		r.silent, r.repaint = false, true
	}
}

// Takes a cursor report, learning the width a probe measured
func (r *Renderer) cursorReport(x, y int) bool {
	if len(r.probes) == 0 {
		return false
	}
	p := r.probes[0]
	r.probes = r.probes[1:]
	if p.what == probeForeign {
		return false
	}
	r.heard()
	if r.rtt < 0 || time.Since(p.sentAt) < r.rtt {
		r.rtt = time.Since(p.sentAt)
	}
	n := x - p.x
	if y != p.y {
		n = -1
	}
	r.retarget = true
	switch p.what {
	case probeREP:
		r.pl.rep = n == 3
	case probeSized:
		r.widths.sized = n == 2
	default:
		if n >= 0 {
			r.widths.learn(p.key.text, p.key.enc, n)
		} else {
			delete(r.widths.pending, p.key)
		}
	}
	defer r.poke()
	return true
}

// Takes a device attributes answer, the end of the handshake when it answers tty's query
func (r *Renderer) deviceAttributes() bool {
	if len(r.da1) == 0 {
		return false
	}
	ours := r.da1[0]
	r.da1 = r.da1[1:]
	if ours {
		r.shaking = false
		r.heard()
		r.poke()
	}
	return ours
}

// Bytes that open the session, the handshake queries, alternate screen and autowrap off
func (r *Renderer) handshake(b []byte, now time.Time) []byte {
	b = append(b, ansi.RequestModeSynchronizedOutput...)
	b = append(b, ansi.RequestModeUnicodeCore...)
	b = append(b, ansi.SetModeUnicodeCore...)
	// The light and dark mode setting makes a supporting terminal report every later switch between light and dark, and the request asks
	// for the current mode
	b = append(b, ansi.SetModeLightDark...)
	b = append(b, ansi.RequestLightDarkReport...)
	// The name and version query identifies a terminal built on xterm.js, which paces mouse wheel steps differently
	b = append(b, ansi.RequestNameVersion...)
	y := r.scratchRow()
	x := r.scratchCol()
	b = cup(b, x, y)
	b = append(b, "x\x1b[2b\x1b[6n"...)
	r.probes = append(r.probes, probe{x: x, y: y, what: probeREP, sentAt: now})
	b = cup(b, x, y)
	b = append(b, "\x1b]66;w=2; \a\x1b[6n"...)
	r.probes = append(r.probes, probe{x: x, y: y, what: probeSized, sentAt: now})
	b = cup(b, x, y)
	b = append(b, "\x1b[K"...)
	b = append(b, ansi.RequestPrimaryDeviceAttributes...)
	r.da1 = append(r.da1, true)
	r.scr.xok, r.scr.yok = false, false
	r.shaking, r.shakeAt = true, now
	return b
}

// scratchRow returns the row for writing probes: the last row, so a report never looks like a modified F3 key
func (r *Renderer) scratchRow() int { return max(r.h-1, 0) }

// scratchCol returns the column where probes start. On a single-row screen the column moves past the F3 ambiguity
func (r *Renderer) scratchCol() int {
	if r.h > 1 {
		return 0
	}
	return min(16, max(r.w-1, 0))
}

// How long a width probe may stay unanswered before its cells are painted provisionally
func (r *Renderer) probeLimit() time.Duration {
	if r.rtt < 0 {
		return probeFloor
	}
	return max(probeFloor, 4*r.rtt)
}
