//go:build windows

package tty

import (
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/windows"
)

// makeRaw saves console modes and enables raw VT input and output processing.
func makeRaw(in, out *os.File) (*ttyState, error) {
	t := &ttyState{in: in, out: out}
	if err := t.saveOrig(); err != nil {
		return nil, err
	}
	st, err := term.MakeRaw(in.Fd())
	if err != nil {
		return nil, err
	}
	t.inState = st
	if t.outState, err = term.GetState(out.Fd()); err != nil {
		return nil, errors.Join(err, t.restore())
	}
	if err := t.vt(); err != nil {
		return nil, errors.Join(err, t.restore())
	}
	return t, nil
}

// vt enables virtual terminal input and output processing flags.
func (t *ttyState) vt() error {
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(t.in.Fd()), &mode); err != nil {
		return err
	}
	if err := windows.SetConsoleMode(windows.Handle(t.in.Fd()), mode|windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
		return err
	}
	if err := windows.GetConsoleMode(windows.Handle(t.out.Fd()), &mode); err != nil {
		return err
	}
	return windows.SetConsoleMode(windows.Handle(t.out.Fd()), mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.DISABLE_NEWLINE_AUTO_RETURN)
}

// raw re-enables raw VT mode after terminal release.
func (t *ttyState) raw() error {
	if _, err := term.MakeRaw(t.in.Fd()); err != nil {
		return err
	}
	return t.vt()
}

// drain discards console input that arrived but was never read, such as a mouse report or the tail of a key sequence still queued
// when the screen let go of the terminal, so the shell or the next program does not receive it as typed text.
func (t *ttyState) drain() {
	windows.FlushConsoleInputBuffer(windows.Handle(t.in.Fd()))
}

// adoptInput redirects standard input to an opened console input handle so resize events are received.
func adoptInput(in *os.File) (func() error, error) {
	if in == os.Stdin {
		return func() error { return nil }, nil
	}
	old, err := windows.GetStdHandle(windows.STD_INPUT_HANDLE)
	if err != nil {
		return nil, err
	}
	if err := windows.SetStdHandle(windows.STD_INPUT_HANDLE, windows.Handle(in.Fd())); err != nil {
		return nil, err
	}
	prev := os.Stdin
	os.Stdin = in
	return func() error {
		os.Stdin = prev
		return windows.SetStdHandle(windows.STD_INPUT_HANDLE, old)
	}, nil
}

// suspend always returns false on Windows because job control is unavailable.
func (p *Program) suspend(string) bool { return false }

// hungUp always returns nil on Windows because console close events send SIGTERM.
func hungUp(*os.File) error { return nil }

// signals listens for console interrupt and termination signals until the returned stop function is called.
func (p *Program) signals() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		defer signal.Stop(ch)
		for {
			select {
			case <-quit:
				return
			case s := <-ch:
				p.terminate(s.(syscall.Signal))
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(quit)
		<-done
	}
}
