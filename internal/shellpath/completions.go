package shellpath

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/install"
	shellpathconfig "github.com/nickheyer/icebath/v2/internal/shellpath/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// writeCompletions writes shell completion scripts and rc sourcing lines for active shells,
// recording created files in the install stamp. If may is non-nil, only allowed paths are written.
func (s *ShellPath) writeCompletions(ctx context.Context, in install.Install, may func(string) bool) ([]string, error) {
	if !s.config.GetBool(shellpathconfig.Completions) {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("No home directory found for this user, so shell completions were not written.")
	}
	login := install.LoginShell()
	var shells, files, rcs []string
	var errs []error
	for _, c := range install.Completions(home) {
		if ctx.Err() != nil {
			return shells, ctx.Err()
		}
		if !completes(c, home, login) {
			continue
		}
		changed := false
		if may == nil || may(c.Path) {
			script, err := cli.Completion(c.Script)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if err := fsx.Write(c.Path, script, 0o644); err != nil {
				errs = append(errs, fmt.Errorf("Failed to write %s completions to %s: %v.", c.Shell.Title(), c.Path, err))
				continue
			}
			files = append(files, c.Path)
			changed = true
		}
		if !fsx.IsFile(c.Path) {
			continue
		}
		for _, rc := range c.RC {
			if slices.Contains(install.ShellLines(rc), c.Line) {
				rcs = append(rcs, rc)
				continue
			}
			if may != nil && !may(rc) {
				continue
			}
			added, err := install.AddShellLine(rc, c.Line)
			if err != nil {
				errs = append(errs, fmt.Errorf("Failed to add %s completion line to %s: %v.", c.Shell.Title(), rc, err))
				continue
			}
			rcs = append(rcs, rc)
			if added {
				changed = true
			}
		}
		if changed {
			shells = append(shells, c.Shell.Title())
		}
	}
	record(in, func(stamp *install.Stamp) {
		stamp.Completions = joined(stamp.Completions, files)
		stamp.RCFiles = joined(stamp.RCFiles, rcs)
	})
	return shells, errors.Join(errs...)
}

// completes reports whether completions should be written for c on this system.
func completes(c install.Completion, home, login string) bool {
	if c.Shell == install.Pwsh && runtime.GOOS == "windows" {
		return len(c.RC) > 0
	}
	return c.Shell.Used(home, login)
}

// joined appends elements from values not already present in list, preserving order.
func joined(list, values []string) []string {
	for _, value := range values {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}

// record updates and persists the install stamp if writable so uninstall can locate added files.
func record(in install.Install, change func(stamp *install.Stamp)) {
	if in.Tree == "" {
		return
	}
	stamp, ok := install.ReadStamp(in.Tree)
	if !ok {
		return
	}
	change(&stamp)
	if err := install.WriteStamp(in.Tree, stamp); err != nil {
		log.Debug().Err(err).Str("tree", in.Tree).Msg("Failed to update install stamp; uninstall may need to search for added files")
	}
}
