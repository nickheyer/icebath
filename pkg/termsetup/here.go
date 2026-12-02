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

// Longest a program the setup asks or runs may take
const programWait = 10 * time.Second

// This computer as the setup reads it: its system, its environment, the home folder of the person, its files, and its programs asked
// within a time limit; a home folder that can't be told leaves the setup only the files its variables name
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

// Carries out the changes of a plan in order: each file copied to its backup first and written whole, keeping the permissions it had, each
// program run, each file of the setup's own taken away; it stops at the first that fails, saying which and what was done before it
func Apply(ctx context.Context, plan Plan) error {
	for i, change := range plan.Changes {
		var err error
		switch {
		case len(change.Run) > 0:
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
			// A file that is a link, as one kept with the person's other settings in a folder of their own often is, is written where it
			// points, so the link stays and what it points at changes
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
				done = " What came before it was done."
			}
			return errors.New(what + " failed: " + strs.Full(err.Error()) + done)
		}
	}
	return nil
}
