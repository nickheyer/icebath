package termsetup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

// Apply executes plan changes sequentially, backing up modified files before writing and stopping at the first error.
func Apply(ctx context.Context, plan Plan) error {
	for i, change := range plan.Changes {
		var err error
		switch {
		case len(change.Run) > 0:
			if len(change.Run) == 4 && change.Run[0] == "defaults" && change.Run[1] == "export" {
				if info, statErr := os.Lstat(change.Run[3]); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
					err = errors.New("refusing to overwrite symbolic link " + change.Run[3])
					break
				}
			}
			ctx, cancel := context.WithTimeout(ctx, programWait)
			out, runErr := exec.CommandContext(ctx, change.Run[0], change.Run[1:]...).CombinedOutput()
			cancel()
			if err = runErr; err != nil && strings.TrimSpace(string(out)) != "" {
				err = errors.New(strings.TrimSpace(string(out)))
			}
		case change.After == nil:
			if err = os.Remove(change.Path); errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		default:
			// Write through symlinks so dotfile links stay intact and only the target file is updated.
			path := change.Path
			if target, linked := filepath.EvalSymlinks(path); linked == nil {
				path = target
			}
			if change.Backup != "" {
				err = fsx.Replace(change.Backup, change.Before, 0o600)
			}
			if err == nil {
				err = fsx.Replace(path, change.After, 0o644)
			}
		}
		if err != nil {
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
