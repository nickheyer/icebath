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

// Bubble Tea's default frame rate, the pace frames are written at
const frameRate = 60

// Least time between two compositions of the view: the terminal takes at most one frame in this time, so a view composed sooner would only
// be replaced by the next one before it is written
const frameInterval = time.Second / frameRate

// Longest a model may take to end the program after a stop request or the loss of the terminal before the program is ended for it
const endGrace = 5 * time.Second

// Failure of a program whose terminal went away under it
var ErrTerminalGone = errors.New("tty: the terminal is gone")

// Program is a Bubble Tea program with terminal bytes, modes, size, job control and restore owned by tty.
type Program struct {
	ctx     context.Context
	model   tea.Model
	tea     *tea.Program
	r       *Renderer
	in      *os.File
	out     *os.File
	opened  []*os.File
	unadopt func() error
	tty     *ttyState
	guard   *guard
	last    atomic.Pointer[tea.View]
	mu      sync.Mutex
	held    bool
	execing bool
	conts   int
	ended   syscall.Signal
	fault   error
	done    chan struct{}
	ready   chan struct{}
	onFrame func(FrameStat)
	onPanic func(any)
	line    func() string
	forget  func() []byte
	sweep   func() string
	lost    sync.Once
	// The answers of a color reach the model whole from the input read (tap.go), so Bubble Tea's reading of them is held back
	colors bool
}

// Program for the model, run on the process's terminal until it quits or ctx ends
func NewProgram(ctx context.Context, model tea.Model) *Program {
	p := &Program{ctx: ctx, model: model, done: make(chan struct{}), ready: make(chan struct{})}
	return p
}

// Has fn told the timing of every frame written to the terminal, set before Run
func (p *Program) OnFrame(fn func(FrameStat)) { p.onFrame = fn }

// OnRelease sets the functions that delete the images the pictures gave the terminal. forget returns the exact bytes, which are written
// before the session is given back, when the program is suspended, runs a command or ends. sweep returns bytes that delete the images
// without knowing them, which the guard writes if the program dies. Set before Run.
func (p *Program) OnRelease(forget func() []byte, sweep func() string) {
	p.forget, p.sweep = forget, sweep
}

// Pictures passes the renderer the pictures that the view being composed shows by screen position, and the renderer draws them with that
// view. Called from the model's View, on the event loop. Nothing is drawn before the program runs.
func (p *Program) Pictures(pics Pictures) {
	select {
	case <-p.ready:
		p.r.Show(pics)
	default:
	}
}

// Has fn told the value of a panic in the model before the program reports it and ends, set before Run
func (p *Program) OnPanic(fn func(any)) { p.onPanic = fn }

// Has fn say the line written to the terminal given back as a stop signal of the operating system suspends the program, as Suspend's line
// is for a suspend the model asks for. Called on the event loop, set before Run, none when nil
func (p *Program) SuspendLine(fn func() string) { p.line = fn }

// Writes bytes to the terminal ahead of the next frame, in the order they are written, as the text of a raw command is: what pictures hand
// the terminal goes this way, so what hands an image over never follows what lets it go. Nothing is written before the program runs or
// once it ended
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

// Sends a message to the model, waiting until the program runs and dropping it once the program ended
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

// Model wrapper that hands each view to the renderer and runs exec requests on the event loop. Bubble Tea asks for the view after every
// message, so a burst of messages, such as the events of a session read back, would compose the whole screen once each. The host composes
// it at most once a frame instead, the last state of a burst always composed at the next frame, and batches queued same-direction vertical
// wheel events until the frame boundary without dropping any events.
type host struct {
	inner tea.Model
	p     *Program
	// A message reached the model since its view was last composed
	stale bool
	// When the view was last composed, and whether a message is on its way to have it composed at the next frame
	composed time.Time
	pending  bool
	// Coalesced same-direction vertical wheel burst waiting for the frame boundary
	wheel struct {
		pending bool
		msg     tea.MouseWheelMsg
		count   int
	}
}

// Asks the event loop for the view again once a frame passed since the last composition, never reaching the model
type composeMsg struct{}

func (h *host) Init() tea.Cmd {
	defer h.p.caught()
	return h.inner.Init()
}

// Tells the panic listener the value of a panic on its way out of the model, the panic going on to Bubble Tea's own report and restore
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
		// The model hears that the window came back from the shell, as it hears a continue nobody in tty asked for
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

// Composes the view when a message reached the model since the last one and a frame has passed, or the renderer waits for a view of a new
// size; sooner, a message is sent to have it composed at the next frame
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

// Composes the view of the model and hands it to the renderer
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

// Composes the view once more when a message reached the model since the last composition, so the screen left at the end shows the state
// the model ended in. Called once the event loop is over, on the goroutine that ran it
func (h *host) settle() {
	h.flushWheel()
	if h.stale {
		h.compose()
	}
}

// Run runs the program until it quits, with the terminal restored before anything it wrote to stderr is shown.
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
	// The stop signals are tty's own, so the model always hears of one and ends the session itself. The answers of a color the terminal
	// sends reach the model whole as well (tap.go), each handed over beside the reading so the reading never waits on the model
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

// Opens the terminal ends, the tty itself for an end that is not one, raw mode on input, and the restore guard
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
			return p.closeEnds(fmt.Errorf("tty: closing an unused terminal end: %w", unusedErr))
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

// Puts the standard input back and closes the terminal ends tty opened, joining any failure to err
func (p *Program) closeEnds(err error) error {
	if p.unadopt != nil {
		err = errors.Join(err, p.unadopt())
	}
	for _, f := range p.opened {
		err = errors.Join(err, f.Close())
	}
	return err
}

// Size of the terminal, COLUMNS and LINES then 80 by 24 standing in for what it does not report
func (p *Program) size() (int, int) {
	w, h, err := term.GetSize(p.out.Fd())
	if err != nil || w <= 0 || h <= 0 {
		w, h = envSize("COLUMNS", 80), envSize("LINES", 24)
	}
	return w, h
}

// Restores the terminal at a clean exit, ends the guard and closes the terminal ends tty opened
func (p *Program) close() error {
	p.r.Release()
	return p.closeEnds(errors.Join(p.tty.restore(), p.guard.finish()))
}

// Messages tty answers or acts on before the model sees them
func (p *Program) filter(_ tea.Model, msg tea.Msg) tea.Msg {
	switch m := msg.(type) {
	case tea.CursorPositionMsg, tea.ModeReportMsg, uv.PrimaryDeviceAttributesEvent:
		if p.r.Reply(msg) {
			return nil
		}
	case tea.WindowSizeMsg:
		p.r.Resize(m.Width, m.Height)
	case tea.BackgroundColorMsg, tea.ForegroundColorMsg:
		// The model has these answers whole from the input read, where it is read as bytes
		if p.colors {
			return nil
		}
	case tea.ColorProfileMsg:
		p.r.SetProfile(m.Profile)
	case tea.TerminalVersionMsg:
		// A terminal built on xterm.js sends the steps of the mouse wheel at a pace of its own, which every wheel follows from its next step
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
		p.release()
		p.reclaim()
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

// Gives the terminal back to the shell, raw mode, modes and the alternate screen undone, input reading paused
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
		p.failLocked(fmt.Errorf("tty: restoring the terminal modes: %w", err))
	}
}

// Takes the terminal again after a release, everything repainted at the next frame
func (p *Program) reclaim() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.held {
		return
	}
	p.held = false
	if err := p.tty.raw(); err != nil {
		p.failLocked(fmt.Errorf("tty: raw mode after a release: %w", err))
		return
	}
	if err := p.tea.RestoreTerminal(); err != nil {
		p.failLocked(fmt.Errorf("tty: input after a release: %w", err))
		return
	}
	w, h := p.size()
	p.r.Resize(w, h)
	p.r.Unhold()
	go p.tea.Send(tea.WindowSizeMsg{Width: w, Height: h})
}

// Keeps the first failure to own the terminal and stops the program, Run returning that failure
func (p *Program) failLocked(err error) {
	if p.fault == nil {
		p.fault = err
	}
	go p.tea.Kill()
}

// Stop request of the model with the line written to the terminal it gave back
type suspendRequest struct{ line string }

// Gives the terminal back, writes the line and stops the process group for the shell, refused without job control
func Suspend(line string) tea.Cmd {
	return func() tea.Msg { return suspendRequest{line: line} }
}

// Answer to a suspend the program refused with the terminal untouched, no shell job control holding its process group
type SuspendRefusedMsg struct{}

// Stop request of the operating system, an interrupt, a terminate or a hangup, that the model answers by ending the program
type TerminateMsg struct{ Signal syscall.Signal }

// Records the first stop request of the operating system and hands it to the model, ending the program for a model that does not in time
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

// Loss of the terminal without a hangup signal, every write to it failing, that the model answers by ending the program
type GoneMsg struct{ Err error }

// Tells the model once that the terminal is gone, ending the program with that failure for a model that does not in time
func (p *Program) gone(err error) {
	p.lost.Do(func() {
		go p.tea.Send(GoneMsg{Err: err})
		time.AfterFunc(endGrace, func() { p.end(fmt.Errorf("%w: %w", ErrTerminalGone, err)) })
	})
}

// Ends a program still running, Run returning the failure when there is one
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

// inputEnded looks whether the terminal is still there once its input read failed or ended.
// A terminal that vanished without a hangup signal ends the input silently.
// Writes fail only when something is drawn.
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

// Signal of the operating system that ended the program, zero when it ended on its own
func (p *Program) Terminated() syscall.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ended
}

// Command handed to the program to run on its terminal
type execRequest struct {
	cmd *exec.Cmd
	fn  func(error) tea.Msg
}

// Runs a command on the terminal, the program paused and its screen given back, fn's message delivered after
func Exec(cmd *exec.Cmd, fn func(error) tea.Msg) tea.Cmd {
	return func() tea.Msg { return execRequest{cmd: cmd, fn: fn} }
}

// Runs an exec request with the terminal released, the child writing to the real terminal and stderr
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
