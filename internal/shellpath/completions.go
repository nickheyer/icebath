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

// Writes the completion scripts of icebath for the shells the person uses, with the marked lines that load them where a shell loads none
// by itself, and records them in the stamp of the install when it has one this user may write: the shells they were written for. Nothing
// when the settings turn completions off
func (s *ShellPath) complete(ctx context.Context, in install.Install) ([]string, error) {
	s.changing.Lock()
	defer s.changing.Unlock()
	return s.writeCompletions(ctx, in, nil)
}

// Writes the completions like complete, with the caller holding the shells' changes. A non-nil may limits the files it writes
func (s *ShellPath) writeCompletions(ctx context.Context, in install.Install, may func(string) bool) ([]string, error) {
	if !s.config.GetBool(shellpathconfig.Completions) {
		return nil, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, errors.New("This computer names no home folder for this user, so no completions were written.")
	}
	login := install.LoginShell()
	var shells, files, rcs []string
	var errs []error
	for _, c := range install.Completions(home) {
		if ctx.Err() != nil {
			return shells, ctx.Err()
		}
		if !completes(c, home, login) || may != nil && !may(c.Path) {
			continue
		}
		script, err := cli.Completion(c.Script)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := fsx.Write(c.Path, script, 0o644); err != nil {
			errs = append(errs, fmt.Errorf("The completions of %s could not be written to %s: %v.", c.Shell.Title(), c.Path, err))
			continue
		}
		files = append(files, c.Path)
		for _, rc := range c.RC {
			if may != nil && !may(rc) && !slices.Contains(install.ShellLines(rc), c.Line) {
				continue
			}
			if _, err := install.AddShellLine(rc, c.Line); err != nil {
				errs = append(errs, fmt.Errorf("%s could not be given the line that loads the completions of %s: %v.", rc, c.Shell.Title(), err))
				continue
			}
			rcs = append(rcs, rc)
		}
		shells = append(shells, c.Shell.Title())
	}
	record(in, func(stamp *install.Stamp) {
		stamp.Completions = joined(stamp.Completions, files)
		stamp.RCFiles = joined(stamp.RCFiles, rcs)
	})
	return shells, errors.Join(errs...)
}

// Whether the completions of the family are written: the person uses the shell, and on Windows a profile of PowerShell is there that
// loads them
func completes(c install.Completion, home, login string) bool {
	if c.Shell == install.Pwsh && runtime.GOOS == "windows" {
		return len(c.RC) > 0
	}
	return c.Shell.Used(home, login)
}

// The list with the values it lacks added, in their order
func joined(list, values []string) []string {
	for _, value := range values {
		if !slices.Contains(list, value) {
			list = append(list, value)
		}
	}
	return list
}

// Changes the stamp of the install and writes it again, when the install has one this user may write, so an uninstall finds what was added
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
		log.Debug().Err(err).Str("tree", in.Tree).Msg("The stamp of the install could not be written, so an uninstall finds what was added by looking")
	}
}
