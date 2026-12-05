package uninstall

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	codex *codexapptransport.Codex
}

func Register(registry *uninstall.Registry, codex *codexapptransport.Codex) {
	registry.Register(left{codex: codex})
}

// Leftovers returns, for every profile, the Codex app servers running for its sessions, which are stopped before anything is removed, and
// its sessions' Codex threads, which Codex stores in its own folder beside the user's own threads. The threads are removed with the
// profile's data. Codex's own threads, settings and sign-in stay unchanged.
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

// of returns one profile's Codex app servers and session threads. All the profile's app servers are stopped together, the first time
// any of their items is stopped.
func (l left) of(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	var stopping sync.Once
	for _, live := range l.codex.Standing(ctx, cfg, false).Live {
		pid := live.PID
		out = append(out, uninstall.Leftover{Title: "Codex app server", Where: strconv.Itoa(pid), Part: uninstall.Program | uninstall.Data,
			Profile: cfg.Profile(), Runs: true, Remove: func(ctx context.Context) error {
				stopping.Do(func() { l.codex.Stop(cfg) })
				if slices.ContainsFunc(l.codex.Standing(ctx, cfg, false).Live, func(still codexapptransport.Live) bool { return still.PID == pid }) {
					return errors.New("It was still running after it was asked to stop.")
				}
				return nil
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
		log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("A profile's Codex session threads could not be listed for an uninstall")
		out = append(out, uninstall.Leftover{Title: "Codex session threads", Where: l.codex.Folder(cfg), Part: uninstall.Data,
			Profile: cfg.Profile(), Kept: "The session list could not be read."})
	case len(threads) > 0:
		out = append(out, uninstall.Leftover{Title: "Codex session threads", Where: l.codex.Folder(cfg), Part: uninstall.Data,
			Profile: cfg.Profile(), Remove: func(ctx context.Context) error {
				_, err := l.codex.Forget(ctx, cfg, threads)
				return err
			}})
	}
	return out
}
