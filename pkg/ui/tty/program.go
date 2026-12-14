package tty

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/term"

	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// frameRate is the target frames per second.
const frameRate = 60

// frameInterval is the minimum interval between view compositions.
const frameInterval = time.Second / frameRate

// endGrace is the timeout waiting for the model to exit after a terminate signal or disconnected terminal.
const endGrace = 5 * time.Second

// ErrTerminalGone is returned by Run when the terminal disconnects and the model misses endGrace.
var ErrTerminalGone = errors.New("tty: the terminal is gone")

// Program is a Bubble Tea program with terminal bytes, modes, size, job control and restore owned by tty.
type Program struct {
	ctx       context.Context
	model     tea.Model
	tea       *tea.Program
	r         *Renderer
	in        *os.File
	out       *os.File
	opened    []*os.File
	unadopt   func() error
	tty       *ttyState
	guard     *guard
	last      atomic.Pointer[tea.View]
	mu        sync.Mutex
	held      bool
	execing   bool
	conts     int
	ended     syscall.Signal
	fault     error
	done      chan struct{}
	ready     chan struct{}
	onFrame   func(FrameStat)
	onPanic   func(any)
	line      func() string
	forget    func() []byte
	sweep     func() string
	lost      sync.Once
	suspended atomic.Bool
	// colors reports whether the input tap delivers OSC 10/11 replies directly, so Bubble Tea's parsed color messages are dropped.
	colors bool
}

// NewProgram creates a Program managing terminal I/O, signals, and rendering for model.
func NewProgram(ctx context.Context, model tea.Model) *Program {
	p := &Program{ctx: ctx, model: model, done: make(chan struct{}), ready: make(chan struct{})}
	return p
}

// OnFrame registers a callback invoked with timing metrics for each written frame. Must be called before Run.
func (p *Program) OnFrame(fn func(FrameStat)) { p.onFrame = fn }

// OnRelease registers callbacks to remove terminal images: forget runs on clean release/suspend,
// and sweep provides fallback bytes for the guard on unexpected exit. Must be called before Run.
func (p *Program) OnRelease(forget func() []byte, sweep func() string) {
	p.forget, p.sweep = forget, sweep
}

// Pictures registers screen-positioned images for the view currently being composed.
func (p *Program) Pictures(pics Pictures) {
	select {
	case <-p.ready:
		p.r.Show(pics)
	default:
	}
}

// OnPanic registers a handler invoked with recovered model panic values before re-panicking. Must be called before Run.
func (p *Program) OnPanic(fn func(any)) { p.onPanic = fn }

// SuspendLine registers a callback returning a message printed before suspending on SIGTSTP.
func (p *Program) SuspendLine(fn func() string) { p.line = fn }

// Write queues raw bytes to the terminal ahead of the next frame, returning no-op before Run or after exit.
func (p *Program) Write(b []byte) (int, error) {
	select {
	case <-p.ready:
	default:
		return len(b), nil
	}
	select {
	case <-p.done:
		return len(b), nil
	default:
	}
	return p.r.Write(b)
}

// Send forwards msg to the Bubble Tea program once ready, dropping it after exit or context cancellation.
func (p *Program) Send(msg tea.Msg) {
	select {
	case <-p.ready:
	case <-p.done:
		return
	case <-p.ctx.Done():
		return
	}
	p.tea.Send(msg)
}

func isVerticalWheel(msg tea.MouseWheelMsg) bool {
	return msg.Button == tea.MouseWheelUp || msg.Button == tea.MouseWheelDown
}

func sameWheel(a, b tea.MouseWheelMsg) bool {
	return a.Button == b.Button && a.X == b.X && a.Y == b.Y && a.Mod == b.Mod
}

// host wraps the user model to rate-limit view compositions to frameInterval
// and coalesce same-direction vertical wheel bursts until the next frame boundary.
type host struct {
	inner tea.Model
	p     *Program
	// stale marks whether Update received a message since the last compose.
	stale bool
	// composed records the timestamp and pending timer state for frame throttling.
	composed time.Time
	pending  bool
	// wheel buffers same-direction vertical wheel events until the frame boundary.
	wheel struct {
		pending bool
		msg     tea.MouseWheelMsg
		count   int
	}
}

// composeMsg triggers a deferred view composition at the next frame boundary.
type composeMsg struct{}

func (h *host) Init() tea.Cmd {
	defer h.p.caught()
	return h.inner.Init()
}

// caught notifies onPanic of recovered model panics before re-panicking so Bubble Tea restores the terminal.
func (p *Program) caught() {
	r := recover()
	if r == nil {
		return
	}
	if p.onPanic != nil {
		p.onPanic(r)
	}
	panic(r)
}

func (h *host) fireOnMouse(msg tea.MouseMsg) {
	if v := h.p.last.Load(); v != nil && v.OnMouse != nil {
		if cmd := v.OnMouse(msg); cmd != nil {
			go h.p.tea.Send(cmd())
		}
	}
}

func (h *host) flushWheel() tea.Cmd {
	if !h.wheel.pending {
		return nil
	}
	msg, count := h.wheel.msg, h.wheel.count
	h.wheel.pending, h.wheel.count = false, 0
	h.stale = true
	var cmds []tea.Cmd
	for range count {
		h.fireOnMouse(msg)
		in, cmd := h.inner.Update(msg)
		h.inner = in
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

func (h *host) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer h.p.caught()
	if _, own := msg.(composeMsg); own {
		h.pending = false
		return h, h.flushWheel()
	}
	if w, ok := msg.(tea.MouseWheelMsg); ok && isVerticalWheel(w) {
		wait := frameInterval - time.Since(h.composed)
		inFrame := wait > 0 && !h.p.r.awaiting()
		if h.wheel.pending && sameWheel(h.wheel.msg, w) {
			h.wheel.count++
			if inFrame {
				return h, nil
			}
			return h, h.flushWheel()
		}
		var pre tea.Cmd
		if h.wheel.pending {
			pre = h.flushWheel()
		}
		if inFrame {
			h.wheel.pending, h.wheel.msg, h.wheel.count = true, w, 1
			h.stale = true
			if !h.pending {
				h.pending = true
				time.AfterFunc(wait, func() { h.p.Send(composeMsg{}) })
			}
			return h, pre
		}
		h.stale = true
		h.fireOnMouse(w)
		in, cmd := h.inner.Update(w)
		h.inner = in
		return h, tea.Batch(pre, cmd)
	}
	pre := h.flushWheel()
	h.stale = true
	switch req := msg.(type) {
	case execRequest:
		h.p.runExec(req)
		return h, pre
	case suspendRequest:
		// Deliver ResumeMsg when returning from suspend, matching external SIGCONT handling.
		msg = SuspendRefusedMsg{}
		if h.p.suspend(req.line) {
			msg = tea.ResumeMsg{}
		}
	case tea.MouseWheelMsg:
		h.fireOnMouse(req)
	}
	in, cmd := h.inner.Update(msg)
	h.inner = in
	return h, tea.Batch(pre, cmd)
}

// View composes the view when stale and either a frame interval elapsed or a resize is pending.
func (h *host) View() tea.View {
	if !h.stale {
		return tea.View{}
	}
	if wait := frameInterval - time.Since(h.composed); wait > 0 && !h.p.r.awaiting() {
		if !h.pending {
			h.pending = true
			time.AfterFunc(wait, func() { h.p.Send(composeMsg{}) })
		}
		return tea.View{}
	}
	h.compose()
	return tea.View{}
}

type cellView interface {
	DirectLines() ([]uv.Line, uint64)
}

// compose renders the model view and hands it to the renderer.
func (h *host) compose() {
	defer h.p.caught()
	began := time.Now()
	v := h.inner.View()
	h.stale, h.composed = false, began
	h.p.last.Store(&v)
	if cv, ok := h.inner.(cellView); ok {
		if lines, seq := cv.DirectLines(); lines != nil {
			h.p.r.renderCells(v, lines, seq, time.Since(began))
			return
		}
	}
	h.p.r.render(v, time.Since(began))
}

// settle clears any un-flushed wheel burst and composes a final stale view after the event loop exits.
func (h *host) settle() {
	h.wheel.pending, h.wheel.count = false, 0
	if h.stale {
		h.compose()
	}
}

// Run executes the program until exit and restores the terminal before flushing captured stderr.
func (p *Program) Run() (model tea.Model, err error) {
	if err := p.open(); err != nil {
		close(p.done)
		return p.model, err
	}
	h := &host{inner: p.model, p: p, stale: true}
	w, hgt := p.size()
	profile := colorprofile.Detect(p.out, os.Environ())
	p.r = NewRenderer(p.out, w, hgt)
	p.r.SetProfile(profile)
	p.r.onRestore = p.guard.restore
	p.r.onFrame, p.r.onDead = p.onFrame, p.gone
	p.r.forget, p.r.sweep = p.forget, p.sweep
	// Handle stop signals directly and tap input for raw OSC 10/11 replies.
	input, colors := tapped(p.in, func(msg tea.Msg) { go p.Send(msg) }, p.inputEnded)
	p.colors = colors
	p.tea = tea.NewProgram(h, tea.WithContext(p.ctx), tea.WithInput(input), tea.WithOutput(p.r), tea.WithoutRenderer(),
		tea.WithoutSignalHandler(), tea.WithFilter(p.filter), tea.WithColorProfile(profile), tea.WithWindowSize(w, hgt))
	close(p.ready)
	stopSignals := p.signals()
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		p.r.Loop(frameInterval, p.done)
	}()
	final, err := p.tea.Run()
	model = h.inner
	if hm, ok := final.(*host); ok {
		model = hm.inner
	}
	if err == nil {
		h.settle()
		p.r.Flush(time.Now())
	}
	close(p.done)
	<-loopDone
	stopSignals()
	closeErr := p.close()
	p.mu.Lock()
	fault := p.fault
	p.mu.Unlock()
	if fault != nil {
		return model, errors.Join(fault, p.r.Err(), closeErr)
	}
	return model, errors.Join(err, p.r.Err(), closeErr)
}

// open opens TTY handles, enables raw mode, and starts the terminal guard.
func (p *Program) open() error {
	p.in, p.out = os.Stdin, os.Stdout
	inTerm, outTerm := term.IsTerminal(p.in.Fd()), term.IsTerminal(p.out.Fd())
	if !inTerm || !outTerm {
		in, out, err := tea.OpenTTY()
		if err != nil {
			return fmt.Errorf("tty: no terminal: %w", err)
		}
		if !inTerm {
			p.in = in
		}
		if !outTerm {
			p.out = out
		}
		ends := []*os.File{in}
		if out != in {
			ends = append(ends, out)
		}
		var unusedErr error
		for _, f := range ends {
			if f == p.in || f == p.out {
				p.opened = append(p.opened, f)
			} else {
				unusedErr = errors.Join(unusedErr, f.Close())
			}
		}
		if unusedErr != nil {
			return p.closeEnds(fmt.Errorf("tty: close unused terminal fd: %w", unusedErr))
		}
	}
	unadopt, err := adoptInput(p.in)
	if err != nil {
		return p.closeEnds(fmt.Errorf("tty: console input: %w", err))
	}
	p.unadopt = unadopt
	st, err := makeRaw(p.in, p.out)
	if err != nil {
		return p.closeEnds(fmt.Errorf("tty: raw mode: %w", err))
	}
	p.tty = st
	if p.guard, err = startGuard(p.in, p.out, st); err != nil {
		return p.closeEnds(errors.Join(fmt.Errorf("tty: guard: %w", err), st.restore()))
	}
	return nil
}

// closeEnds restores standard input adoption and closes any TTY descriptors opened by open.
func (p *Program) closeEnds(err error) error {
	if p.unadopt != nil {
		err = errors.Join(err, p.unadopt())
	}
	for _, f := range p.opened {
		err = errors.Join(err, f.Close())
	}
	return err
}

// size returns the terminal dimensions, falling back to COLUMNS/LINES and 80x24.
func (p *Program) size() (int, int) {
	w, h, err := term.GetSize(p.out.Fd())
	if err != nil || w <= 0 || h <= 0 {
		w, h = envSize("COLUMNS", 80), envSize("LINES", 24)
	}
	return w, h
}

// close releases the renderer, restores terminal modes, discards unread input, and stops the guard.
func (p *Program) close() error {
	p.r.Release()
	err := p.tty.restore()
	p.tty.drain()
	return p.closeEnds(errors.Join(err, p.guard.finish()))
}

// filter intercepts terminal probe replies, resize, color, version, suspend, and mouse events.
func (p *Program) filter(_ tea.Model, msg tea.Msg) tea.Msg {
	switch m := msg.(type) {
	case tea.CursorPositionMsg, tea.ModeReportMsg, uv.PrimaryDeviceAttributesEvent:
		if p.r.Reply(msg) {
			return nil
		}
	case tea.WindowSizeMsg:
		p.r.Resize(m.Width, m.Height)
	case tea.BackgroundColorMsg, tea.ForegroundColorMsg:
		// Drop Bubble Tea's parsed color messages when the input tap delivers raw replies.
		if p.colors {
			return nil
		}
	case tea.ColorProfileMsg:
		p.r.SetProfile(m.Profile)
	case tea.TerminalVersionMsg:
		// Enable xterm.js wheel pacing when the terminal reports xterm.js.
		if strings.HasPrefix(strings.ToLower(m.Name), "xterm.js") {
			wheel.Xterm()
		}
	case tea.SuspendMsg:
		line := ""
		if p.line != nil {
			line = p.line()
		}
		if p.suspend(line) {
			return tea.ResumeMsg{}
		}
		return SuspendRefusedMsg{}
	case tea.ResumeMsg:
		if p.suspended.CompareAndSwap(true, false) {
			p.release()
			p.reclaim()
		} else {
			p.refresh()
		}
	case tea.MouseClickMsg, tea.MouseReleaseMsg, tea.MouseMotionMsg:
		if v := p.last.Load(); v != nil && v.OnMouse != nil {
			if cmd := v.OnMouse(m.(tea.MouseMsg)); cmd != nil {
				go p.tea.Send(cmd())
			}
		}
	}
	if msg == tea.ClearScreen() {
		p.r.Clear()
	}
	return msg
}

// release pauses input reading, restores terminal modes, and discards unread input before shell handoff.
func (p *Program) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held {
		return
	}
	p.held = true
	p.r.Hold()
	if err := p.tea.ReleaseTerminal(); err != nil {
		p.failLocked(fmt.Errorf("tty: releasing input: %w", err))
	}
	p.r.Release()
	if err := p.tty.restore(); err != nil {
		p.failLocked(fmt.Errorf("tty: restore terminal modes: %w", err))
	}
	p.tty.drain()
}

// reclaim re-enters raw mode, resumes input, and triggers a full repaint after release.
func (p *Program) reclaim() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.held {
		return
	}
	p.held = false
	if err := p.tty.raw(); err != nil {
		p.failLocked(fmt.Errorf("tty: raw mode after release: %w", err))
		return
	}
	if err := p.tea.RestoreTerminal(); err != nil {
		p.failLocked(fmt.Errorf("tty: restore input after release: %w", err))
		return
	}
	w, h := p.size()
	p.r.Resize(w, h)
	p.r.Unhold()
	go p.tea.Send(tea.WindowSizeMsg{Width: w, Height: h})
}

// refresh non-destructively re-applies raw mode and triggers a full repaint on external SIGCONT without draining unread input.
func (p *Program) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held {
		return
	}
	if err := p.tty.raw(); err != nil {
		p.failLocked(fmt.Errorf("tty: raw mode on resume: %w", err))
		return
	}
	w, h := p.size()
	p.r.Resize(w, h)
	p.r.Clear()
	go p.tea.Send(tea.WindowSizeMsg{Width: w, Height: h})
}

// failLocked records the first terminal error and terminates the program.
func (p *Program) failLocked(err error) {
	if p.fault == nil {
		p.fault = err
	}
	go p.tea.Kill()
}

// suspendRequest asks the program to release the terminal and suspend the process group.
type suspendRequest struct{ line string }

// Suspend returns a command that suspends the process group if shell job control is available.
func Suspend(line string) tea.Cmd {
	return func() tea.Msg { return suspendRequest{line: line} }
}

// SuspendRefusedMsg is sent when a suspend request is rejected because job control is unavailable.
type SuspendRefusedMsg struct{}

// TerminateMsg notifies the model of an OS termination signal.
type TerminateMsg struct{ Signal syscall.Signal }

// terminate forwards the first termination signal to the model and schedules a forced exit after endGrace.
func (p *Program) terminate(s syscall.Signal) {
	p.mu.Lock()
	first := p.ended == 0
	if first {
		p.ended = s
	}
	p.mu.Unlock()
	if first {
		go p.tea.Send(TerminateMsg{Signal: s})
		time.AfterFunc(endGrace, func() { p.end(nil) })
	}
}

// GoneMsg notifies the model that the terminal disconnected without a signal.
type GoneMsg struct{ Err error }

// gone notifies the model once that the terminal is gone and schedules a forced exit after endGrace.
func (p *Program) gone(err error) {
	p.lost.Do(func() {
		go p.tea.Send(GoneMsg{Err: err})
		time.AfterFunc(endGrace, func() { p.end(fmt.Errorf("%w: %w", ErrTerminalGone, err)) })
	})
}

// end records fault if unset and terminates the Bubble Tea program.
func (p *Program) end(fault error) {
	select {
	case <-p.done:
		return
	default:
	}
	p.mu.Lock()
	if fault != nil && p.fault == nil {
		p.fault = fault
	}
	p.mu.Unlock()
	p.tea.Kill()
}

// inputEnded checks whether the output terminal hung up when input reads fail or reach EOF.
func (p *Program) inputEnded(error) {
	p.mu.Lock()
	held := p.held
	p.mu.Unlock()
	if held {
		return
	}
	if err := hungUp(p.out); err != nil {
		p.gone(err)
	}
}

// Terminated returns the signal that terminated the program, or 0 if none.
func (p *Program) Terminated() syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ended
}

// execRequest requests running an external command with the terminal released.
type execRequest struct {
	cmd *exec.Cmd
	fn  func(error) tea.Msg
}

// Exec returns a command that runs cmd with the terminal released and delivers fn(err) after.
func Exec(cmd *exec.Cmd, fn func(error) tea.Msg) tea.Cmd {
	return func() tea.Msg { return execRequest{cmd: cmd, fn: fn} }
}

// runExec executes an external command with the terminal released and stderr pointing to original stderr.
func (p *Program) runExec(req execRequest) {
	p.mu.Lock()
	p.execing = true
	p.mu.Unlock()
	p.release()
	c := req.cmd
	if c.Stdin == nil {
		c.Stdin = p.in
	}
	if c.Stdout == nil {
		c.Stdout = p.out
	}
	if c.Stderr == nil {
		c.Stderr = p.guard.stderr()
	}
	err := c.Run()
	p.mu.Lock()
	p.execing = false
	p.mu.Unlock()
	p.reclaim()
	if req.fn != nil {
		msg := req.fn(err)
		go p.tea.Send(msg)
	}
}
