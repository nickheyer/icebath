package terminal

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Captured stores the exit code and output from a completed local command.
type Captured struct {
	Code   int
	Stdout string
	Stderr string
}

// ErrTimedOut is returned when a local command exceeds its timeout.
var ErrTimedOut = errors.New("The command did not finish in time.")

// Capture runs argv without stdin, captures stdout and stderr, and kills the process group on timeout or context cancellation.
// A nil env defaults to the host machine environment.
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

// ExitError represents a local command that exited with a non-zero status.
type ExitError struct {
	Argv   []string
	Code   int
	Stderr string
}

// Error formats the command name, exit status, stderr detail, and full argument list.
func (e *ExitError) Error() string {
	text := strs.Quote(e.Argv[:min(2, len(e.Argv))]...) + " exited with status " + strconv.Itoa(e.Code)
	if detail := strings.TrimSpace(e.Stderr); detail != "" {
		text += ": " + detail
	}
	return text + " (command " + strs.Quote(e.Argv...) + ")"
}

// Err returns an *ExitError for argv if Code is non-zero, or nil.
func (c *Captured) Err(argv []string) error {
	if c.Code == 0 {
		return nil
	}
	return &ExitError{Argv: argv, Code: c.Code, Stderr: c.Stderr}
}
