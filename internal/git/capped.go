package git

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Capped runs git without stdin, capturing up to most stdout bytes and killing the process group if output exceeds that limit.
// It returns the partial result and truncated=true if capped, or an error on start failure or timeout.
func Capped(ctx context.Context, dir string, env map[string]string, timeout time.Duration, most int, args ...string) (*Result, bool, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	explicit := env
	env = environ(env)
	exe := executable(env)
	if err := guard(exe, explicit); err != nil {
		return nil, false, err
	}
	cmd := exec.CommandContext(run, exe, args...)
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

// heads buffers up to most bytes and cancels the process once exceeded.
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
