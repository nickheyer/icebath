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

// handshakeLimit caps how long the initial render waits for handshake replies before painting.
const handshakeLimit = time.Second

// probeFloor is the minimum timeout for a width probe before painting provisionally.
const probeFloor = 250 * time.Millisecond

// probe tracks an in-flight width or capability query awaiting a cursor position report.
type probe struct {
	key    probeKey
	x, y   int
	what   int
	sentAt time.Time
}

// Probe types matched against incoming cursor position reports.
const (
	probeWidth = iota
	probeREP
	probeSized
	probeForeign
)

// Renderer converts Bubble Tea views into minimal terminal escape sequences.
type Renderer struct {
	// writing serializes writes to r.out and blocks Hold until in-flight writes finish; always acquired before mu.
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
	// Per-row readiness flags and frame synchronization state.
	settled  []bool
	retarget bool
	synced   bool
	// undone caches the session undo sequence passed to the guard when it changes.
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
	// erased records whether the full screen was cleared since the last accepted frame.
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
	// waiting mirrors awaitView for lock-free reads from the event loop.
	waiting   atomic.Bool
	restore   []byte
	onRestore func([]byte)
	// fails counts consecutive write errors.
	fails int
	// onDead is invoked once when consecutive write errors reach deadWriteLimit.
	onDead func(error)
	// onFrame receives timing metrics for each written frame.
	onFrame func(FrameStat)
	// viewTook accumulates view-build duration until the next written frame.
	viewTook time.Duration

	// pics and next store current and staged screen-positioned images; drawn and work track live placements.
	pics, next Pictures
	given      bool
	drawn      []Picture
	work       pictureWork
	// swapped marks rows containing kitty image cells so swap updates force a row rebuild.
	swapped []bool
	// forget and sweep supply image-cleanup bytes on release and guard crash recovery.
	forget func() []byte
	sweep  func() string
}

// Show stages screen-positioned images to take effect with the next composed view.
func (r *Renderer) Show(pics Pictures) {
	r.mu.Lock()
	r.next, r.given = pics, true
	r.mu.Unlock()
}

// install applies staged pictures and invalidates kitty cell rows if color swaps changed. Caller must hold mu.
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

// NewRenderer creates a Renderer for a w x h terminal writing to out.
func NewRenderer(out io.Writer, w, h int) *Renderer {
	links := newLinkTable()
	r := &Renderer{out: out, parse: newParser(links), widths: newWidths(), w: w, h: h,
		profile: colorprofile.TrueColor, wake: make(chan struct{}, 1), rtt: -1}
	r.scr = newScreen(w, h, links)
	return r
}

// poke wakes the flush loop.
func (r *Renderer) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Render queues view v for the next frame, replacing any undrawn earlier view.
func (r *Renderer) Render(v tea.View) { r.render(v, 0) }

// render queues view v and records the duration spent building it.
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

// awaiting reports without locking whether the renderer is waiting for a new view (such as after resize).
func (r *Renderer) awaiting() bool { return r.waiting.Load() }

// Write queues raw bytes ahead of the next frame and tracks embedded queries.
func (r *Renderer) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.pass = append(r.pass, p...)
	r.noteQueries(p)
	r.mu.Unlock()
	r.poke()
	return len(p), nil
}

// noteQueries records foreign CPR and DA1 queries so their replies are not consumed as renderer probes.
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

// Resize updates the terminal dimensions and queues a full repaint, clearing stale pictures until a new view arrives.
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

// Hold pauses frame writes after any in-flight write completes.
func (r *Renderer) Hold() {
	r.writing.Lock()
	defer r.writing.Unlock()
	r.mu.Lock()
	r.held = true
	r.mu.Unlock()
}

// Unhold resumes frame writes and schedules a full repaint.
func (r *Renderer) Unhold() {
	r.mu.Lock()
	r.held = false
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Clear schedules a full screen clear and repaint.
func (r *Renderer) Clear() {
	r.mu.Lock()
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Reenter clears entered and mode tracking so the next flush re-enters alt screen, reapplies modes, and repaints.
func (r *Renderer) Reenter() {
	r.mu.Lock()
	r.entered = false
	r.shown = nil
	r.repaint = true
	r.mu.Unlock()
	r.poke()
}

// Reply consumes terminal responses matching renderer probes and reports whether msg was handled.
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

// heard marks the terminal as responsive and triggers a repaint if it had previously timed out.
func (r *Renderer) heard() {
	r.answered = true
	if r.silent {
		r.silent, r.repaint = false, true
	}
}

// cursorReport consumes an in-flight probe's cursor position report.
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

// deviceAttributes consumes an in-flight DA1 reply and ends the handshake when ours.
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

// handshake appends initial terminal capability queries and mode probes.
func (r *Renderer) handshake(b []byte, now time.Time) []byte {
	b = append(b, ansi.RequestModeSynchronizedOutput...)
	b = append(b, ansi.RequestModeUnicodeCore...)
	b = append(b, ansi.SetModeUnicodeCore...)
	// Enable and query terminal light/dark mode notifications.
	b = append(b, ansi.SetModeLightDark...)
	b = append(b, ansi.RequestLightDarkReport...)
	// Query terminal name/version to detect xterm.js wheel pacing.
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

// scratchRow returns the bottom row for width probes to avoid modified F3 key ambiguity.
func (r *Renderer) scratchRow() int { return max(r.h-1, 0) }

// scratchCol returns the probe start column, shifted past column 16 on single-row screens.
func (r *Renderer) scratchCol() int {
	if r.h > 1 {
		return 0
	}
	return min(16, max(r.w-1, 0))
}

// probeLimit returns the timeout before a width probe is treated as provisional.
func (r *Renderer) probeLimit() time.Duration {
	if r.rtt < 0 {
		return probeFloor
	}
	return max(probeFloor, 4*r.rtt)
}
