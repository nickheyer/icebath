package security

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	logs *logs.Logs
}

// Register registers file permission checks for profile and shared log directories.
func Register(host *security.Security, lg *logs.Logs) {
	host.Register(checks{logs: lg})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "logs.readable", Title: "Who can read the profile's logs", Run: c.profile},
		{Name: "logs.shared", Title: "Who can read the shared logs", Global: true, Run: c.shared},
	}
}

// profile checks permissions on the active profile's log directory.
func (c checks) profile(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	return readable(cfg, c.logs.FolderOf(cfg.Profile()), "the logs for the profile "+cfg.Profile())
}

// shared checks permissions on the shared logs directory.
func (c checks) shared(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	return readable(cfg, c.logs.Folder(), "the shared logs")
}

// readable checks whether dir or any contained files are readable by others, using Low severity when the parent icebath directory already
// restricts access on Unix. Repair restricts access to the owner.
func readable(cfg *config.Config, dir, what string) ([]security.Finding, error) {
	home, err := security.Others(cfg.Dir())
	if err != nil {
		return nil, err
	}
	var open []string
	var reach security.Reach
	err = filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := entry.Name()
		if entry.Type()&fs.ModeSymlink != 0 || strings.HasPrefix(name, ".probe-") || strings.HasPrefix(name, ".icebath-probe-") {
			return nil
		}
		found, err := security.Others(at)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if found.Read {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, at)
		}
		return nil
	})
	if err != nil || len(open) == 0 {
		return nil, err
	}
	severity := security.Medium
	if runtime.GOOS != "windows" && !home.Open() {
		severity = security.Low
	}
	return []security.Finding{{Key: dir, Severity: severity, Title: reach.Subject() + " can read " + what,
		About: strs.Count(len(open), "file or folder") + " in " + filepath.Clean(dir) + " can be read by " + strs.Lower(reach.Subject()) + ". The " +
			"logs contain the agent's actions, the messages it answered and key suffixes.",
		Fix: "Restrict " + dir + " and its contents to your user.", Repairs: "Restricts " + dir + " and all logs inside to owner-only access.",
		Repair: func(context.Context) (string, error) {
			for _, at := range open {
				if err := security.Private(at); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return "", err
				}
			}
			return "Restricted " + dir + " and its log files to owner-only access.", nil
		}}}, nil
}
