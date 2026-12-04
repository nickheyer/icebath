package git

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Runs git as Run does with no input, its output read up to the bytes given: a run that writes more is stopped with every process it
// started, its result holding what came before, and cut says so. An error when it could not start or timed out first
func Capped(ctx context.Context, dir string, env map[string]string, timeout time.Duration, most int, args ...string) (*Result, bool, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	env = environ(env)
	cmd := exec.CommandContext(run, packages.Lookup("git", env), args...)
	cmd.Dir = dir
	cmd.Env = proc.Environ(env)
	stdout := &heads{most: most, stop: stop}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	group(cmd)
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, false, &TimeoutError{Args: args, Timeout: timeout}
	}
	result := &Result{Stdout: strings.ToValidUTF8(stdout.kept.String(), "�"), Stderr: strings.ToValidUTF8(stderr.String(), "�")}
	if stdout.cut {
		return result, true, nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		result.Code = exit.ExitCode()
		return result, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return result, false, nil
}

// Writer that keeps the first bytes of a run's output up to the bound given and stops the run once more comes
type heads struct {
	kept bytes.Buffer
	most int
	cut  bool
	stop context.CancelFunc
}

func (b *heads) Write(data []byte) (int, error) {
	room := b.most - b.kept.Len()
	if room >= len(data) {
		return b.kept.Write(data)
	}
	b.kept.Write(data[:max(room, 0)])
	if !b.cut {
		b.cut = true
		b.stop()
	}
	return len(data), nil
}
