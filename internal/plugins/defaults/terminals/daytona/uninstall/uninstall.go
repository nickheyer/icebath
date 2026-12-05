package uninstall

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	daytonaterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/daytona/terminal"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

// listWait limits how long listing one account's sandboxes may take.
const listWait = 30 * time.Second

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the sandboxes icebath created on the profiles' Daytona accounts, which outlive icebath and cost money while they exist.
// A started sandbox is stopped when the program is removed, and each sandbox is deleted with its files when its profile's data is removed,
// or every profile's data for an account several profiles share.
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
			log.Warn().Err(err).Str("profile", name).Msg("A profile's Daytona sandboxes could not be listed for an uninstall")
			out = append(out, uninstall.Leftover{Title: "Daytona sandboxes", Part: uninstall.Data, Profile: name,
				Kept: "Daytona did not answer, so they were not checked."})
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
				out = append(out, uninstall.Leftover{Title: "Daytona sandbox", Where: sandbox.Name, Part: uninstall.Program | uninstall.Data,
					Profile: owner, Runs: true,
					Remove: func(ctx context.Context) error { return daytonaterminal.StopSandbox(ctx, f.cfg, sandbox.ID) }})
			}
			out = append(out, uninstall.Leftover{Title: "Daytona sandbox", Where: sandbox.Name, Part: uninstall.Data, Profile: owner,
				Remove: func(ctx context.Context) error { return daytonaterminal.DeleteSandbox(ctx, f.cfg, sandbox.ID) }})
		}
	}
	return out
}
