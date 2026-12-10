package tty

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// guardMarkerEnv passes the end-of-session stderr marker to the guard process.
const guardMarkerEnv = "ICEBATH_TTY_GUARD_MARKER"

// answerWait is the maximum time finish waits for the guard acknowledgement.
const answerWait = 3 * time.Second

// guard manages the external process that buffers stderr while raw mode is active,
// restoring terminal modes and printing buffered stderr if the main process exits unexpectedly.
type guard struct {
	cmd    *exec.Cmd
	ctrl   *os.File
	ack    *os.File
	real   *os.File
	marker string
	mu     sync.Mutex
	over   bool
	err    error
}

// send writes a control command to the guard outside g.mu, restoring stderr if the pipe fails.
func (g *guard) send(line string) {
	g.mu.Lock()
	over := g.over
	g.mu.Unlock()
	if over {
		return
	}
	if _, err := g.ctrl.WriteString(line + "\n"); err != nil {
		g.mu.Lock()
		if !g.over {
			g.lostLocked(fmt.Errorf("tty: guard control: %w", err))
		}
		g.mu.Unlock()
	}
}

// lostLocked stops the guard watch and restores stderr directly.
func (g *guard) lostLocked(err error) {
	g.over = true
	g.err = errors.Join(err, restoreStderr(g.real))
}

// restore sends the current terminal undo byte sequence to the guard.
func (g *guard) restore(b []byte) { g.send("u" + escaped(b)) }

// escaped encodes b in octal \0NNN form for printf %b.
func escaped(b []byte) string {
	var s strings.Builder
	for _, c := range b {
		if c >= ' ' && c <= '~' && c != '\\' {
			s.WriteByte(c)
		} else {
			fmt.Fprintf(&s, `\0%03o`, c)
		}
	}
	return s.String()
}

// stderr returns the original stderr file for child processes.
func (g *guard) stderr() *os.File {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return os.Stderr
	}
	return g.real
}

// finish writes the end marker, notifies the guard, waits up to answerWait for ack, and restores stderr.
func (g *guard) finish() error {
	g.mu.Lock()
	over := g.over
	g.mu.Unlock()
	var err error
	done := make(chan error, 1)
	if over {
		// Signal any remaining guard process to exit without altering the terminal.
		go func() {
			g.ctrl.WriteString("q\n")
			done <- nil
		}()
	} else {
		stderr := os.Stderr
		go func() {
			var errs error
			if _, werr := stderr.WriteString(g.marker + "e\n"); werr != nil {
				errs = fmt.Errorf("tty: guard end marker: %w", werr)
			}
			g.send("d")
			var b [1]byte
			if _, rerr := g.ack.Read(b[:]); rerr != nil {
				errs = errors.Join(errs, fmt.Errorf("tty: guard acknowledgement: %w", rerr))
			}
			done <- errs
		}()
	}
	select {
	case err = <-done:
	case <-time.After(answerWait):
	}
	g.mu.Lock()
	if !g.over {
		g.over = true
		g.err = restoreStderr(g.real)
	}
	err = errors.Join(err, g.err)
	g.mu.Unlock()
	return errors.Join(err, g.ctrl.Close(), g.ack.Close())
}

// startGuard launches the terminal guard process and redirects stderr to its capture pipe.
func startGuard(in, out *os.File, st *ttyState) (_ *guard, err error) {
	var opened []*os.File
	var started *exec.Cmd
	defer func() {
		if err == nil {
			return
		}
		for _, f := range opened {
			err = errors.Join(err, f.Close())
		}
		if started != nil {
			err = errors.Join(err, started.Wait())
		}
	}()
	g := &guard{marker: "icebath-tty-" + strs.Random(16)}
	pipe := func() (*os.File, *os.File, error) {
		r, w, err := os.Pipe()
		if err == nil {
			opened = append(opened, r, w)
		}
		return r, w, err
	}
	ctrlR, ctrlW, err := pipe()
	if err != nil {
		return nil, err
	}
	ackR, ackW, err := pipe()
	if err != nil {
		return nil, err
	}
	capR, capW, err := pipe()
	if err != nil {
		return nil, err
	}
	real, err := dupStderr()
	if err != nil {
		return nil, err
	}
	opened = append(opened, real)
	g.ctrl, g.ack, g.real = ctrlW, ackR, real
	g.cmd = guardCommand()
	// Pass the host environment plus the guard marker variable.
	vars := proc.Machine()
	vars[guardMarkerEnv] = g.marker
	g.cmd.Env = proc.Environ(vars)
	if err := spawnGuard(g.cmd, []*os.File{ctrlR, ackW, capR, real, in, out}); err != nil {
		return nil, err
	}
	started = g.cmd
	opened = []*os.File{ctrlW, ackR, capW, real}
	if err := errors.Join(ctrlR.Close(), ackW.Close(), capR.Close()); err != nil {
		return nil, err
	}
	opened = []*os.File{ctrlW, ackR}
	if err := redirectStderr(capW); err != nil {
		return nil, errors.Join(err, restoreStderr(real))
	}
	go g.watch()
	g.send("m" + st.orig)
	return g, nil
}

// watch restores stderr if the guard process exits before the session ends.
func (g *guard) watch() {
	err := g.cmd.Wait()
	if err == nil {
		err = errGuardExited
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.over {
		g.lostLocked(fmt.Errorf("tty: guard ended early: %w", err))
	}
}

// errGuardExited indicates the guard process exited before the session ended.
var errGuardExited = errors.New("exited")
