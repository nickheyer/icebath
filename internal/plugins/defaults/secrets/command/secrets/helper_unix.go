//go:build !windows

package secrets

import (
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

	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// helper runs command through sh -c in its own session, caps stdout at maxOutput, and kills the process group on timeout or overflow.
// It returns stdout and true on success, or logs only the failure reason (never output) and returns false.
func helper(ctx context.Context, command string, timeout time.Duration, env map[string]string) (string, string, secrets.Failure, bool) {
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
	stdout := &limitedBuffer{limit: maxOutput, cancel: cancel}
	cmd.Stdout = stdout
	if err := cmd.Start(); err != nil {
		errno := "unknown"
		if pathErr, ok := errors.AsType[*os.PathError](err); ok {
			if en, ok := pathErr.Err.(syscall.Errno); ok {
				errno = unix.ErrnoName(en)
			}
		}
		log.Warn().Str("errno", errno).Msg("Secret store helper command could not start, so no variables were set")
		return "", "Helper command failed, so no variables were set. Check the logs for details.", secrets.Internal, false
	}
	err := cmd.Wait()
	if stdout.over.Load() {
		log.Warn().Int("limit", maxOutput).Msg("Secret store helper command exceeded output limit, so no variables were set")
		return "", "Secrets command output exceeds 1 MiB.", secrets.Internal, false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		log.Warn().Dur("timeout", timeout).Msg("Secret store helper command timed out, so no variables were set")
		return "", "Helper command timed out, so no variables were set.", secrets.Timeout, false
	}
	if err != nil {
		code := 0
		if cmd.ProcessState != nil {
			code = proc.ExitCode(cmd.ProcessState)
		}
		if code < 0 {
			log.Warn().Str("signal", unix.SignalName(syscall.Signal(-code))).
				Msg("Secret store helper command was terminated, so no variables were set")
		} else {
			log.Warn().Int("code", code).Msg("Secret store helper command failed, so no variables were set")
		}
		return "", "Helper command failed, so no variables were set. Check the logs for details.", secrets.Internal, false
	}
	return strings.ToValidUTF8(stdout.buf.String(), "\ufffd"), "", "", true
}
