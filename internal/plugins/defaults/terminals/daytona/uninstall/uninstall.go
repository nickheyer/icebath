package uninstall

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	daytonaterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/daytona/terminal"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

// Longest the sandboxes of one account take to be listed
const listWait = 30 * time.Second

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// The sandboxes icebath made on the Daytona accounts of the profiles, which outlive icebath and cost while they are kept: a started one is
// stopped when the program goes, and each is deleted with its files when the data of its profile goes, or of every profile for an account
// several profiles share
func (left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	type found struct {
		cfg       *config.Config
		sandboxes []daytonaterminal.Sandbox
		profiles  []string
	}
	var accounts []string
	by := map[string]*found{}
	var out []uninstall.Leftover
	for _, name := range names {
		listing, cancel := context.WithTimeout(ctx, listWait)
		sandboxes, account, has, err := daytonaterminal.SandboxesOf(listing, cfg.In(name))
		cancel()
		switch {
		case !has:
			continue
		case err != nil:
			out = append(out, uninstall.Leftover{Title: "Daytona sandboxes", Where: "The Daytona account of " + name, Part: uninstall.Data,
				Profile: name, Kept: "Daytona did not list the sandboxes, so they could not be looked at: " + err.Error()})
			continue
		}
		if by[account] == nil {
			accounts = append(accounts, account)
			by[account] = &found{cfg: cfg.In(name), sandboxes: sandboxes}
		}
		by[account].profiles = append(by[account].profiles, name)
	}
	for _, account := range accounts {
		f := by[account]
		owner := ""
		if len(f.profiles) == 1 {
			owner = f.profiles[0]
		}
		for _, sandbox := range f.sandboxes {
			if sandbox.Started {
				out = append(out, uninstall.Leftover{Title: "Daytona sandbox running", Where: sandbox.Name,
					Part: uninstall.Program | uninstall.Data, Profile: owner, Runs: true,
					Remove: func(ctx context.Context) error { return daytonaterminal.StopSandbox(ctx, f.cfg, sandbox.ID) }})
			}
			out = append(out, uninstall.Leftover{Title: "Daytona sandbox and its files", Where: sandbox.Name, Part: uninstall.Data,
				Profile: owner, Remove: func(ctx context.Context) error { return daytonaterminal.DeleteSandbox(ctx, f.cfg, sandbox.ID) }})
		}
	}
	return out
}
