package terminal

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Output of a program of this machine run to its end
type Captured struct {
	Code   int
	Stdout string
	Stderr string
}

// A program of this machine that ran past its time
var ErrTimedOut = errors.New("The command did not finish in time.")

// Runs a program of this machine with its output captured and no stdin, its whole process group killed once it runs past the timeout or
// ctx ends. env nil gives it the variables of this machine alone, so a program that works for a profile is handed that profile's
func Capture(ctx context.Context, argv []string, timeout time.Duration, env []string) (*Captured, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if env == nil {
		env = proc.Environ(proc.Machine())
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	NewSession(cmd)
	cmd.Cancel = func() error {
		if err := SignalGroup(cmd.Process.Pid, true); err != nil && !errors.Is(err, ErrGone) {
			return cmd.Process.Kill()
		}
		return nil
	}
	if err := launch(cmd); err != nil {
		return nil, err
	}
	err := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ErrTimedOut
	}
	captured := &Captured{Stdout: strings.ToValidUTF8(stdout.String(), "�"), Stderr: strings.ToValidUTF8(stderr.String(), "�")}
	if err != nil {
		if _, exited := errors.AsType[*exec.ExitError](err); !exited {
			return nil, err
		}
		captured.Code = exitCode(cmd, err)
	}
	return captured, nil
}

// ExitError is a local program that exited with a non-zero status.
type ExitError struct {
	Argv   []string
	Code   int
	Stderr string
}

// Error says the program and its exit status first, then what it printed to stderr, then the whole command.
func (e *ExitError) Error() string {
	text := strs.Quote(e.Argv[:min(2, len(e.Argv))]...) + " exited with status " + strconv.Itoa(e.Code)
	if detail := strings.TrimSpace(e.Stderr); detail != "" {
		text += ": " + detail
	}
	return text + " (command " + strs.Quote(e.Argv...) + ")"
}

// Error of the program that ran argv, nil when it exited zero
func (c *Captured) Err(argv []string) error {
	if c.Code == 0 {
		return nil
	}
	return &ExitError{Argv: argv, Code: c.Code, Stderr: c.Stderr}
}
