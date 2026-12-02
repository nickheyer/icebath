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

// Environment variable naming the marker the program writes to stderr at a clean end, after which the guard holds nothing back
const guardMarkerEnv = "ICEBATH_TTY_GUARD_MARKER"

// Longest the end of a session waits for the guard's answer, above the two seconds the guard waits for the marker
const answerWait = 3 * time.Second

// Program side of the guard, a process of another program that holds what the program writes to stderr while it owns the terminal, so
// a program that dies without ending the session still has the terminal put back and that stderr shown. The guard reads lines: m and the
// modes the terminal had, u and the bytes that undo the session as printf %b reads them back, d at a clean end, q once it was lost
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

// Writes one line to the guard, taking stderr back from a guard that can no longer read it. The write holds no lock, so one the guard
// does not read leaves the rest of the program free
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

// Ends the guard's watch early, stderr pointed back at the terminal so writes to it cannot hit a dead pipe
func (g *guard) lostLocked(err error) {
	g.over = true
	g.err = errors.Join(err, restoreStderr(g.real))
}

// Tells the guard the bytes that undo the session as it stands
func (g *guard) restore(b []byte) { g.send("u" + escaped(b)) }

// Bytes as printf %b reads them back: printable ASCII as it is, the backslash and every other byte as \0 and three octal digits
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

// Stderr as it was before the program captured it, where children write
func (g *guard) stderr() *os.File {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.over {
		return os.Stderr
	}
	return g.real
}

// Ends the session once the terminal is back: the marker on stderr and d to the guard, which shows what stderr held and answers, and the
// real stderr in place again before it returns. Both go and the answer comes back off this goroutine, so a guard that is stopped or
// wedged holds the end back for answerWait at the most
func (g *guard) finish() error {
	g.mu.Lock()
	over := g.over
	g.mu.Unlock()
	var err error
	done := make(chan error, 1)
	if over {
		// What may still run of a guard that was lost hears that the session ended without it, so it leaves the terminal as it is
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

// Starts the guard on the terminal ends and moves stderr into it, closing everything it opened when it fails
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
	// The guard reads nothing of the program's environment but its marker, so it starts with this machine's variables alone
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

// Waits for the guard process, taking stderr back when it ends before the session does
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

// Error for a guard that exited before the session ended
var errGuardExited = errors.New("exited")
