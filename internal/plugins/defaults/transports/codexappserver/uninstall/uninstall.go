package uninstall

import (
	"context"
	"fmt"
	"maps"

	"github.com/nickheyer/icebath/v2/internal/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type left struct {
	codex *codexapptransport.Codex
}

func Register(registry *uninstall.Registry, codex *codexapptransport.Codex) {
	registry.Register(left{codex: codex})
}

// The app servers of the Codex app running for the sessions of the profile, stopped before anything goes, and the Codex threads of its
// sessions, which Codex keeps in its own folder beside the person's own threads: they go with the data of the profile, Codex's own threads,
// settings and sign-in staying as they are
func (l left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if live := l.codex.Standing(ctx, cfg, false).Live; len(live) > 0 {
		out = append(out, uninstall.Leftover{Title: "Codex app servers", Where: strs.Count(len(live), "process"), Part: uninstall.Program | uninstall.Data,
			Profile: cfg.Profile(), Runs: true, Remove: func(context.Context) error {
				l.codex.Stop(cfg)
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
		out = append(out, uninstall.Leftover{Title: "Codex threads of sessions", Where: l.codex.Folder(cfg), Part: uninstall.Data,
			Profile: cfg.Profile(), Kept: "The sessions could not be read to find them: " + strs.Full(err.Error())})
	case len(threads) > 0:
		out = append(out, uninstall.Leftover{Title: "Codex threads of sessions", Part: uninstall.Data, Profile: cfg.Profile(),
			Where: fmt.Sprintf("%s in %s", strs.Count(len(threads), "thread"), l.codex.Folder(cfg)),
			Remove: func(ctx context.Context) error {
				_, err := l.codex.Forget(ctx, cfg, threads)
				return err
			}})
	}
	return out
}
