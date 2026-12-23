package terminal

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// mountsCwd reports whether a container for a session working in dir mounts dir as its workspace: the rule mount applies before it
// checks that dir exists.
func mountsCwd(cfg *config.Config, dir string) bool {
	return dir != "" && (cfg.GetBool(dockerconfig.MountCwd) || windowsDrive().MatchString(dir) || windowsDrive().MatchString(absHost(dir)))
}

// workspaced is the subset of docker inspect output that ties a container to folders on this computer.
type workspaced struct {
	ID     string
	Config struct {
		Labels map[string]string
	}
	Mounts []struct {
		Type        string
		Source      string
		Destination string
	}
}

// unmount removes every icebath container, running or stopped, bound to host folder dir or a folder inside it: one labeled with dir's
// workspace digest, or one with a bind mount of a folder in dir. A bind mount keeps the deleted folder, so such a container's commands
// would never see the folder made in its place; a live environment starts a fresh container on its next command. Files the container
// wrote into its other host folders are handed back to their owner first, as every removal does.
func (r *registrant) unmount(ctx context.Context, cfg *config.Config, dir string) {
	docker := r.engine(cfg)
	if docker.program == "" || dir == "" {
		return
	}
	listing := docker.query(ctx, 15*time.Second, "workspace container docker ps failed", "workspace container docker ps returned nonzero",
		"ps", "-a", "--filter", "label="+agentLabel+"=1", "--format", "{{.ID}}")
	if listing == nil {
		return
	}
	ids := strings.Fields(listing.Stdout)
	if len(ids) == 0 {
		return
	}
	// A container removed between the listing and the inspection makes inspect exit nonzero while it still prints the others.
	captured := docker.query(ctx, 30*time.Second, "workspace container docker inspect failed", "", append([]string{"inspect"}, ids...)...)
	if captured == nil {
		return
	}
	var found []workspaced
	if err := json.Unmarshal([]byte(captured.Stdout), &found); err != nil {
		log.Debug().Err(err).Msg("Workspace containers could not be read from docker inspect")
		return
	}
	digest := strings.TrimPrefix(workspaceKey(dir), "default:ws:")
	folder := fsx.Resolved(absHost(dir))
	for _, c := range found {
		bound := c.Config.Labels[workspaceLabel] == digest
		var binds []bind
		for _, m := range c.Mounts {
			if m.Type != "bind" || m.Source == "" {
				continue
			}
			binds = append(binds, bind{host: m.Source, sandbox: m.Destination})
			bound = bound || fsx.Within(fsx.Resolved(m.Source), folder)
		}
		if !bound {
			continue
		}
		r.remove(ctx, cfg, docker, c.ID, binds)
		log.Info().Str("container", short(c.ID)).Str("folder", dir).Msg("Removed a container bound to a deleted folder that is being made again")
	}
}
