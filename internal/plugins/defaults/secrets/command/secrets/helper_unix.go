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

// helper runs command through sh -c in its own session and kills the process group on timeout.
// It returns stdout and true on success, or logs only the failure reason (never output) and returns false.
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
		log.Warn().Str("errno", errno).Msg("Secret store helper command could not start; no variables were set")
		return "", false
	}
	err := cmd.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Warn().Dur("timeout", timeout).Msg("Secret store helper command timed out; no variables were set")
		return "", false
	}
	if err != nil {
		code := 0
		if cmd.ProcessState != nil {
			code = proc.ExitCode(cmd.ProcessState)
		}
		if code < 0 {
			log.Warn().Str("signal", unix.SignalName(syscall.Signal(-code))).
				Msg("Secret store helper command was terminated; no variables were set")
		} else {
			log.Warn().Int("code", code).Msg("Secret store helper command failed; no variables were set")
		}
		return "", false
	}
	if stdout.Len() > maxOutput {
		log.Warn().Int("limit", maxOutput).Msg("Secret store helper command exceeded output limit; no variables were set")
		return "", false
	}
	return strings.ToValidUTF8(stdout.String(), "�"), true
}
