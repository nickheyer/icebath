package uninstall

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/terminal"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct {
	host *terminal.Terminal
}

func Register(registry *uninstall.Registry, host *terminal.Terminal) {
	registry.Register(left{host: host})
}

// Leftovers reports leftover Docker or Podman sandbox containers, transfer helpers, and the default sandbox image.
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
		runtime := "Docker"
		if sandbox.Podman(found.Program) {
			runtime = "Podman"
		}
		if err != nil {
			log.Warn().Err(err).Str("profile", name).Msg("Failed to list container runtime sandboxes for profile during uninstall")
			out = append(out, uninstall.Leftover{Title: "Sandbox containers", Where: found.Program, Part: uninstall.Program | uninstall.Data,
				Kept: runtime + " did not respond, so containers were not checked."})
			continue
		}
		// Keep the shared sandbox image if any remaining container still uses it.
		staying := false
		for _, c := range found.Containers {
			if containers[c.ID] {
				continue
			}
			containers[c.ID] = true
			if c.Handback {
				out = append(out, uninstall.Leftover{Title: "Sandbox transfer container", Where: c.Name, Part: uninstall.Program | uninstall.Data,
					Runs: true, Remove: func(ctx context.Context) error { return found.Remove(ctx, c.ID) }})
				continue
			}
			of := ""
			if config.Named(c.Profile) && cfg.Exists(c.Profile) {
				of = c.Profile
			}
			if c.Running {
				out = append(out, uninstall.Leftover{Title: "Sandbox container", Where: c.Name, Part: uninstall.Program | uninstall.Data,
					Profile: of, Runs: true, Remove: func(ctx context.Context) error { return found.Stop(ctx, c.ID) }})
			}
			out = append(out, uninstall.Leftover{Title: "Sandbox container", Where: c.Name, Part: uninstall.Data, Profile: of,
				Remove: func(ctx context.Context) error { return found.Remove(ctx, c.ID) }})
			if !scope.Takes(uninstall.Data, of) {
				staying = true
			}
		}
		if found.Image {
			image := uninstall.Leftover{Title: runtime + " sandbox image", Where: sandbox.Image, Part: uninstall.Program,
				Remove: found.RemoveImage}
			if staying {
				image.Kept = "Remaining sandbox containers still use it."
			}
			out = append(out, image)
		}
	}
	return out
}
