package termsetup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// programWait bounds external command execution time.
const programWait = 10 * time.Second

// Here returns a System wired to the current OS, environment, home directory, filesystem, and subprocess runner.
func Here(ctx context.Context) System {
	home, _ := os.UserHomeDir()
	return System{GOOS: runtime.GOOS, Env: os.Getenv, Home: home, Now: time.Now(), Read: os.ReadFile,
		Ask: func(argv ...string) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, programWait)
			defer cancel()
			out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
			return string(out), err
		}}
}

// Apply executes plan changes sequentially, backing up modified files before writing and running trailing cleanup steps on failure.
func Apply(ctx context.Context, plan Plan) error {
	for i, change := range plan.Changes {
		if err := applyChange(ctx, change); err != nil {
			cleanCtx := context.WithoutCancel(ctx)
			for _, later := range plan.Changes[i+1:] {
				if later.Cleanup {
					_ = applyChange(cleanCtx, later)
				}
			}
			what := change.Path
			if len(change.Run) > 0 {
				what = strings.Join(change.Run, " ")
			}
			done := ""
			if i > 0 {
				done = " Earlier changes were applied."
			}
			return errors.New(what + " failed: " + strs.Full(err.Error()) + done)
		}
	}
	return nil
}

// applyChange executes a single command, file removal, or backed-up file replacement.
func applyChange(ctx context.Context, change Change) error {
	switch {
	case len(change.Run) > 0:
		if len(change.Run) == 4 && change.Run[0] == "defaults" && change.Run[1] == "export" {
			if info, statErr := os.Lstat(change.Run[3]); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
				return errors.New("refusing to overwrite symbolic link " + change.Run[3])
			}
		}
		ctx, cancel := context.WithTimeout(ctx, programWait)
		out, err := exec.CommandContext(ctx, change.Run[0], change.Run[1:]...).CombinedOutput()
		cancel()
		if err != nil && strings.TrimSpace(string(out)) != "" {
			return errors.New(strings.TrimSpace(string(out)))
		}
		return err
	case change.After == nil:
		if err := os.Remove(change.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	default:
		// Write through symlinks so dotfile links stay intact and only the target file is updated.
		path := change.Path
		if target, linked := fsx.Real(path); linked == nil {
			path = target
		}
		if change.Backup != "" {
			if err := fsx.Replace(change.Backup, change.Before, 0o600); err != nil {
				return err
			}
		}
		return fsx.Replace(path, change.After, 0o644)
	}
}
