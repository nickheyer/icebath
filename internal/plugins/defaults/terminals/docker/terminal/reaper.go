package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// Container labels applied by icebath for lookup and matching.
	agentLabel       = "icebath-agent"
	taskLabel        = "icebath-task-id"
	profileLabel     = "icebath-profile"
	egressLabel      = "icebath-egress"
	environmentLabel = "icebath-environment"
	// Label storing the workspace path digest for persistent idle containers.
	workspaceLabel = "icebath-workspace"
)

// Matches task IDs scoped to a specific workspace, compiled on first use.
var workspaceTask = lazyRegexp(`:ws:([0-9a-f]{16})$`)

// Matches a workspace digest, compiled on first use.
var workspaceDigest = lazyRegexp(`^[0-9a-f]{16}$`)

// reap removes old exited containers for the profile once per run, preserving recently stopped and idle workspace containers.
func (r *registrant) reap(ctx context.Context, cfg *config.Config, docker engine, shared string) {
	if !cfg.GetBool(dockerconfig.OrphanReaper) {
		return
	}
	profile := identity(cfg, shared)
	r.mu.Lock()
	if r.reaped[profile] {
		r.mu.Unlock()
		return
	}
	r.reaped[profile] = true
	r.mu.Unlock()
	maxAge := 2 * max(cfg.GetDuration(terminalconfig.Lifetime), time.Minute)
	if removed := r.reapOrphans(ctx, cfg, docker, maxAge, profile); removed > 0 {
		// Log the unexpanded shared key rather than its label hash.
		record := log.Info().Int("count", removed).Str("profile", cfg.Profile())
		if shared != "" {
			record = record.Str("shared", terminal.Written(cfg, dockerconfig.SharedContainerKey))
		}
		record.Msg("Docker orphan reaper removed stale containers")
	}
}

func (r *registrant) reapOrphans(ctx context.Context, cfg *config.Config, docker engine, maxAge time.Duration, profile string) int {
	listing := docker.query(ctx, 15*time.Second, "orphan reaper docker ps failed", "orphan reaper docker ps returned nonzero", "ps", "-a",
		"--filter", "label="+agentLabel+"=1", "--filter", "status=exited", "--filter", "label="+profileLabel+"="+label(profile), "--format", "{{.ID}}")
	if listing == nil {
		return 0
	}
	removed := 0
	for _, line := range strings.Split(listing.Stdout, "\n") {
		id := strings.TrimSpace(line)
		if id == "" {
			continue
		}
		finished, ok := finishedAt(ctx, docker, id)
		if !ok {
			continue
		}
		age := time.Since(finished)
		if age < maxAge {
			continue
		}
		if idleWorkspace(ctx, docker, id) {
			continue
		}
		if i := inspect(ctx, docker, id); i != nil {
			if binds := sandboxBinds(cfg, i); len(binds) > 0 {
				r.handBack(ctx, cfg, docker, id, binds, i)
			}
		}
		captured := docker.query(ctx, 30*time.Second, "orphan reaper docker rm failed", "", "rm", id)
		switch {
		case captured == nil:
		case captured.Code == 0:
			removed++
			log.Info().Str("id", short(id)).Int("age_seconds", int(age.Seconds())).Msg("Reaped orphan container")
		default:
			log.Debug().Str("id", short(id)).Str("stderr", strings.TrimSpace(captured.Stderr)).Msg("docker rm failed")
		}
	}
	return removed
}

// finishedAt parses the container's State.FinishedAt timestamp.
func finishedAt(ctx context.Context, docker engine, id string) (time.Time, bool) {
	captured := docker.query(ctx, 10*time.Second, "orphan reaper docker inspect failed", "", "inspect", "--format", "{{.State.FinishedAt}}", id)
	if captured == nil || captured.Code != 0 {
		return time.Time{}, false
	}
	raw := strings.TrimSpace(captured.Stdout)
	if raw == "" || strings.HasPrefix(raw, "0001-01-01") {
		return time.Time{}, false
	}
	finished, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		log.Debug().Str("raw", raw).Err(err).Msg("could not parse FinishedAt")
		return time.Time{}, false
	}
	return finished, true
}

// idleWorkspace reports whether a container is a persistent workspace container kept for reuse.
func idleWorkspace(ctx context.Context, docker engine, id string) bool {
	captured := docker.query(ctx, 10*time.Second, "orphan reaper docker inspect failed", "", "inspect", "--format",
		`{{index .Config.Labels "`+workspaceLabel+`"}}`, id)
	return captured != nil && captured.Code == 0 && workspaceDigest().MatchString(strings.TrimSpace(captured.Stdout))
}

// workspaceKey returns a deterministic task key for a workspace directory.
func workspaceKey(dir string) string {
	sum := sha256.Sum256([]byte(fsx.Written(dir)))
	return "default:ws:" + hex.EncodeToString(sum[:])[:16]
}
