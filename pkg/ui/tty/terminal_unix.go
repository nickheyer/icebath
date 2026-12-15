//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly || solaris || illumos || aix

package tty

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"
)

// makeRaw saves initial termios modes and switches in to raw mode.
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
	return t, nil
}

// raw re-enables raw mode on in after terminal release.
func (t *ttyState) raw() error {
	_, err := term.MakeRaw(t.in.Fd())
	return err
}

// drain discards input that arrived but was never read, such as a mouse report or the tail of a key sequence still queued when the
// screen let go of the terminal, so the shell or the next program does not receive it as typed text.
func (t *ttyState) drain() {
	flushInput(int(t.in.Fd()))
}

// adoptInput is a no-op on Unix because the reader can poll any file descriptor.
func adoptInput(*os.File) (func() error, error) {
	return func() error { return nil }, nil
}

// JobControl reports whether the process group is managed by a shell with job control (not orphaned).
func JobControl() bool {
	// Asked for by the process, not as the group of the caller: that call answers with one value on some systems and two on others.
	pgrp, err := unix.Getpgid(0)
	if err != nil {
		return false
	}
	sid, err := unix.Getsid(0)
	if err != nil {
		return false
	}
	pid := os.Getpid()
	for range 64 {
		ppid, err := parentOf(pid)
		if err != nil || ppid <= 1 {
			return false
		}
		ppg, err := unix.Getpgid(ppid)
		if err != nil {
			return false
		}
		if ppg != pgrp {
			psid, err := unix.Getsid(ppid)
			return err == nil && psid == sid
		}
		pid = ppid
	}
	return false
}

// stopGroup suspends the process group with SIGTSTP and waits for SIGCONT.
func stopGroup() error {
	cont := make(chan os.Signal, 1)
	signal.Notify(cont, syscall.SIGCONT)
	defer signal.Stop(cont)
	restore, err := stopDefault()
	if err != nil {
		return err
	}
	<-cont
	return restore()
}

// hungUp returns EIO/ENXIO if the terminal has disconnected, or nil otherwise.
func hungUp(out *os.File) error {
	_, _, err := term.GetSize(out.Fd())
	if errors.Is(err, unix.EIO) || errors.Is(err, unix.ENXIO) {
		return err
	}
	return nil
}

// signals listens for resize, job control, and termination signals until the returned stop function is called.
func (p *Program) signals() func() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGWINCH, syscall.SIGTSTP, syscall.SIGCONT, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	quit := make(chan struct{})
	sizes := make(chan [2]int, 1)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-quit:
				return
			case sz := <-sizes:
				p.tea.Send(tea.WindowSizeMsg{Width: sz[0], Height: sz[1]})
			}
		}
	}()
	go func() {
		defer wg.Done()
		w, h := p.size()
		for {
			select {
			case <-quit:
				return
			case s := <-ch:
				switch s {
				case syscall.SIGWINCH:
					if nw, nh := p.size(); nw != w || nh != h {
						w, h = nw, nh
						select {
						case <-sizes:
						default:
						}
						sizes <- [2]int{w, h}
					}
				case syscall.SIGTSTP:
					p.stopSignal()
				case syscall.SIGCONT:
					p.contSignal()
				case syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP:
					p.terminate(s.(syscall.Signal))
				}
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(quit)
		wg.Wait()
	}
}

// suspend releases the terminal, prints line, suspends the process group, and reclaims the terminal.
func (p *Program) suspend(line string) bool {
	if !JobControl() {
		return false
	}
	p.release()
	if line != "" {
		if _, err := p.out.WriteString(line); err != nil {
			p.mu.Lock()
			p.failLocked(fmt.Errorf("tty: write suspend line: %w", err))
			p.mu.Unlock()
			return true
		}
	}
	p.mu.Lock()
	p.conts++
	p.mu.Unlock()
	p.suspended.Store(true)
	if err := stopGroup(); err != nil {
		p.suspended.Store(false)
		p.mu.Lock()
		p.conts--
		p.failLocked(fmt.Errorf("tty: stop process group: %w", err))
		p.mu.Unlock()
		return true
	}
	p.suspended.Store(false)
	p.reclaim()
	return true
}

// stopSignal handles SIGTSTP by suspending in place during exec or forwarding SuspendMsg to the event loop.
func (p *Program) stopSignal() {
	if !JobControl() {
		return
	}
	p.mu.Lock()
	owned := p.execing
	if owned {
		p.conts++
	}
	p.mu.Unlock()
	if !owned {
		go p.tea.Send(tea.SuspendMsg{})
		return
	}
	if err := stopGroup(); err != nil {
		p.mu.Lock()
		p.conts--
		p.failLocked(fmt.Errorf("tty: stop process group: %w", err))
		p.mu.Unlock()
	}
}

// contSignal forwards external SIGCONT as ResumeMsg unless triggered internally or during exec.
func (p *Program) contSignal() {
	p.mu.Lock()
	own := p.conts > 0
	if own {
		p.conts--
	}
	owned := p.execing
	p.mu.Unlock()
	if !own && !owned {
		go p.tea.Send(tea.ResumeMsg{})
	}
}
