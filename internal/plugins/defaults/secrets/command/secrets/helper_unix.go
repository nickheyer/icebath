//go:build !windows

package secrets

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Runs the helper through sh -c in a session of its own, killed with everything it started at the timeout. Its stdout, false after
// logging only how it failed, never what it printed
func helper(ctx context.Context, command string, timeout time.Duration, env map[string]string) (string, bool) {
	child := maps.Clone(env)
	if child == nil {
		child = map[string]string{}
	}
	child["ICEBATH_SECRET_KEY"] = ""
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, proc.Shell(), "-c", command)
	cmd.Env = proc.Environ(child)
	terminal.NewSession(cmd)
	cmd.Cancel = func() error {
		if err := terminal.SignalGroup(cmd.Process.Pid, true); err != nil && !errors.Is(err, terminal.ErrGone) {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		errno := "unknown"
		if pathErr, ok := errors.AsType[*os.PathError](err); ok {
			if en, ok := pathErr.Err.(syscall.Errno); ok {
				errno = unix.ErrnoName(en)
			}
		}
		log.Warn().Str("errno", errno).Msg("The helper command of the secret store could not start, so it set no variables")
		return "", false
	}
	err := cmd.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Warn().Dur("timeout", timeout).Msg("The helper command of the secret store did not finish in time, so it set no variables")
		return "", false
	}
	if err != nil {
		code := 0
		if cmd.ProcessState != nil {
			code = proc.ExitCode(cmd.ProcessState)
		}
		if code < 0 {
			log.Warn().Str("signal", unix.SignalName(syscall.Signal(-code))).
				Msg("The helper command of the secret store was stopped, so it set no variables")
		} else {
			log.Warn().Int("code", code).Msg("The helper command of the secret store failed, so it set no variables")
		}
		return "", false
	}
	if stdout.Len() > maxOutput {
		log.Warn().Int("limit", maxOutput).Msg("The helper command of the secret store printed more than it may, so it set no variables")
		return "", false
	}
	return strings.ToValidUTF8(stdout.String(), "�"), true
}
