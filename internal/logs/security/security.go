package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"runtime"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	logs *logs.Logs
}

// What makes the logs unsafe: logs others can read, which hold what the agent did, the messages it answered and the ends of keys
func Register(host *security.Security, lg *logs.Logs) {
	host.Register(checks{logs: lg})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "logs.readable", Title: "Who can read the logs of the profile", Run: c.profile},
		{Name: "logs.shared", Title: "Who can read the logs of no profile", Global: true, Run: c.shared},
	}
}

// Whether others can read the logs of the profile
func (c checks) profile(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	return readable(cfg, c.logs.FolderOf(cfg.Profile()), "the logs of the profile "+cfg.Profile())
}

// Whether others can read the logs of no profile, those of the server and of the process itself
func (c checks) shared(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	return readable(cfg, c.logs.Folder(), "the logs of no profile")
}

// Whether others can read the logs in the folder or the folder itself: of Low severity where the icebath folder above already shuts others
// out, as it does on Linux and macOS, of Medium otherwise. Repair makes each the owner's alone
func readable(cfg *config.Config, dir, what string) ([]security.Finding, error) {
	home, err := security.Others(cfg.Dir())
	if err != nil {
		return nil, err
	}
	var open []string
	var reach security.Reach
	err = filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		found, err := security.Others(at)
		if err != nil {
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
		About: strs.Count(len(open), "file or folder") + " of " + fsx.Tilde(dir) + " let " + strs.Lower(reach.Subject()) + " read them. The " +
			"logs hold what the agent did, the messages it answered and the ends of keys.",
		Fix: "Let only you read " + dir + " and what is in it.", Repairs: "Makes " + dir + " and every log in it yours alone.",
		Repair: func(context.Context) (string, error) {
			for _, at := range open {
				if err := security.Private(at); err != nil {
					return "", err
				}
			}
			return "Only you may read " + dir + " and the logs in it now.", nil
		}}}, nil
}
