package uninstall

import (
	"context"
	"maps"
	"strconv"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct {
	codex *codexapptransport.Codex
}

func Register(registry *uninstall.Registry, codex *codexapptransport.Codex) {
	registry.Register(left{codex: codex})
}

// Leftovers reports running Codex app servers and icebath-owned Codex threads across profiles while leaving user-owned Codex threads and settings untouched.
func (l left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		out = append(out, l.of(ctx, cfg.In(name))...)
	}
	return out
}

// of collects running Codex app servers and session-bound Codex threads for a single profile.
func (l left) of(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	var stopping sync.Once
	var stopped error
	for _, live := range l.codex.Standing(ctx, cfg, false).Live {
		out = append(out, uninstall.Leftover{Title: "Codex app server", Where: strconv.Itoa(live.PID), Part: uninstall.Program | uninstall.Data,
			Profile: cfg.Profile(), Runs: true, Remove: func(ctx context.Context) error {
				stopping.Do(func() { _, stopped = l.codex.Stop(ctx, cfg) })
				return stopped
			}})
	}
	threads, err := l.codex.Threads(ctx, cfg)
	if err == nil {
		var orphans map[string]codexapptransport.Bound
		if orphans, err = l.codex.Orphans(ctx, cfg); err == nil {
			maps.Copy(threads, orphans)
		}
	}
	switch {
	case err != nil:
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Failed to list Codex session threads for uninstall")
		out = append(out, uninstall.Leftover{Title: "Codex session threads", Where: l.codex.Folder(cfg), Part: uninstall.Data,
			Profile: cfg.Profile(), Kept: "Could not read session list."})
	case len(threads) > 0:
		out = append(out, uninstall.Leftover{Title: "Codex session threads", Where: l.codex.Folder(cfg), Part: uninstall.Data,
			Profile: cfg.Profile(), Remove: func(ctx context.Context) error {
				_, err := l.codex.Forget(ctx, cfg, threads)
				return err
			}})
	}
	return out
}
