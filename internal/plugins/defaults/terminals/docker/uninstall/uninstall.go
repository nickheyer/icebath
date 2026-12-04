package uninstall

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	dockerterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/terminal"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	host *terminal.Terminal
}

func Register(registry *uninstall.Registry, host *terminal.Terminal) {
	registry.Register(left{host: host})
}

// What icebath left on the container runtimes of the profiles: each container of a sandbox is stopped when the program goes and removed,
// with the files in it, when the data of its profile goes. The helpers that hand files back go with either. And the image icebath builds
// goes with the program unless a container that stays runs it
func (l left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	scope := uninstall.ScopeOf(ctx)
	var out []uninstall.Leftover
	seen := map[string]bool{}
	containers := map[string]bool{}
	for _, name := range names {
		found, has, err := dockerterminal.LeftOn(ctx, l.host, cfg.In(name))
		if !has || seen[found.Daemon] {
			continue
		}
		seen[found.Daemon] = true
		if err != nil {
			out = append(out, uninstall.Leftover{Title: "Sandbox containers", Where: found.Program, Part: uninstall.Program | uninstall.Data,
				Kept: fmt.Sprintf("The container runtime did not answer, so its containers could not be looked at: %s", err.Error())})
			continue
		}
		// A container of this runtime that stays keeps the image it may run
		staying := false
		for _, c := range found.Containers {
			if containers[c.ID] {
				continue
			}
			containers[c.ID] = true
			if c.Handback {
				out = append(out, uninstall.Leftover{Title: "Container handing sandbox files back", Where: c.Name,
					Part: uninstall.Program | uninstall.Data, Runs: true, Remove: func(ctx context.Context) error { return found.Remove(ctx, c.ID) }})
				continue
			}
			of := ""
			if config.Named(c.Profile) && cfg.Exists(c.Profile) {
				of = c.Profile
			}
			if c.Running {
				out = append(out, uninstall.Leftover{Title: "Sandbox container running", Where: c.Name, Part: uninstall.Program | uninstall.Data,
					Profile: of, Runs: true, Remove: func(ctx context.Context) error { return found.Stop(ctx, c.ID) }})
			}
			out = append(out, uninstall.Leftover{Title: "Sandbox container and its files", Where: c.Name, Part: uninstall.Data, Profile: of,
				Remove: func(ctx context.Context) error { return found.Remove(ctx, c.ID) }})
			if !scope.Takes(uninstall.Data, of) {
				staying = true
			}
		}
		if found.Image {
			image := uninstall.Leftover{Title: "Sandbox image icebath built", Where: sandbox.Image + " on " + found.Program,
				Part: uninstall.Program, Remove: found.RemoveImage}
			if staying {
				image.Kept = "Sandbox containers that stay may run on it."
			}
			out = append(out, image)
		}
	}
	return out
}
