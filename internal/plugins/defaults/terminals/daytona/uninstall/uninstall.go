package uninstall

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	daytonaterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/daytona/terminal"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

// listWait limits how long listing an account's sandboxes can take.
const listWait = 30 * time.Second

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns Daytona sandboxes created by icebath so uninstall can stop running instances and delete persisted sandboxes.
func (left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	type found struct {
		cfg       *config.Config
		sandboxes []daytonaterminal.Sandbox
	}
	var accounts []string
	by := map[string]*found{}
	// Map local profile tags to names so orphaned sandboxes from deleted profiles can be detected.
	owners := map[string]string{}
	var out []uninstall.Leftover
	for _, name := range names {
		owners[terminal.ProfileTag(cfg.In(name))] = name
		listing, cancel := context.WithTimeout(ctx, listWait)
		sandboxes, account, has, err := daytonaterminal.SandboxesOf(listing, cfg.In(name))
		cancel()
		switch {
		case !has:
			continue
		case err != nil:
			log.Warn().Err(err).Str("profile", name).Msg("Failed to list Daytona sandboxes for profile during uninstall")
			out = append(out, uninstall.Leftover{Title: "Daytona sandboxes", Part: uninstall.Data, Profile: name,
				Kept: "Daytona did not respond, so sandboxes were not checked."})
			continue
		}
		if by[account] == nil {
			accounts = append(accounts, account)
			by[account] = &found{cfg: cfg.In(name), sandboxes: sandboxes}
		}
	}
	for _, account := range accounts {
		f := by[account]
		for _, sandbox := range f.sandboxes {
			owner := owners[sandbox.Profile]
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
