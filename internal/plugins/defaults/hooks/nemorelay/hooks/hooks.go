package hooks

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
)

type points struct {
	runtimes *runtimes.Runtimes
}

func Register(registry *hooks.Registry, rt *runtimes.Runtimes) {
	registry.Register(points{runtimes: rt})
}

// Hooks returns NeMo Relay lifecycle hooks when enabled. Their handlers skip cleanly on errors, so turns never block.
func (p points) Hooks(cfg *config.Config) []hooks.Hook {
	if !runtimes.On(cfg) {
		return nil
	}
	r := p.runtimes
	on := func(point string, take func(ctx context.Context, event hooks.Event)) hooks.Hook {
		return hooks.Hook{Point: point, Name: "nemorelay[" + point + "]", Owner: "nemorelay",
			Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
				defer func() {
					if fault := recover(); fault != nil {
						log.Warn().Str("point", point).Interface("panic", fault).Msg("NeMo Relay hook panicked, so the session goes on without it")
					}
				}()
				take(ctx, event)
				return nil, nil
			}}
	}
	set := []hooks.Hook{
		on(hooks.PreLLMCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Prompt); ok {
				r.Prompted(ctx, cfg, e)
			}
		}),
		on(hooks.SessionEnd, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.TurnEnded); ok {
				r.TurnEnded(ctx, cfg, e)
			}
		}),
		on(hooks.PreAPIRequest, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIRequest); ok {
				r.Requested(ctx, cfg, e)
			}
		}),
		on(hooks.PostAPIRequest, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIResponse); ok {
				r.Answered(ctx, cfg, e)
			}
		}),
		on(hooks.APIRequestError, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIError); ok {
				r.RequestFailed(ctx, cfg, e)
			}
		}),
		on(hooks.PreAuxiliaryCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.AuxRequest); ok {
				r.HelperAsked(ctx, cfg, e)
			}
		}),
		on(hooks.PostAuxiliaryCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.AuxResponse); ok {
				r.HelperAnswered(ctx, cfg, e)
			}
		}),
		on(hooks.SubagentStart, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.SubagentStarted); ok {
				r.SubagentStarted(ctx, cfg, e)
			}
		}),
		on(hooks.SubagentStop, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.SubagentStopped); ok {
				r.SubagentStopped(ctx, cfg, e)
			}
		}),
		on(hooks.CompactionMarked, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.CompactionMark); ok {
				r.Marked(ctx, cfg, e)
			}
		}),
		on(hooks.SessionFinalize, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Finalized); ok {
				r.Closed(ctx, cfg, e.Reason, e.Session)
			}
		}),
		on(hooks.SessionReset, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Reset); ok && e.Old != nil {
				r.Closed(ctx, cfg, e.Reason, *e.Old)
			}
		}),
		on(hooks.SessionDelete, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Deleted); ok {
				r.Closed(ctx, cfg, e.Reason, append([]string{e.Session}, e.IDs...)...)
			}
		}),
	}
	// Only subscribe to compaction events when segment rotation is enabled.
	if cfg.GetBool(nemorelayconfig.RotateOnCompaction) {
		set = append(set, on(hooks.PostCompaction, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Compacted); ok {
				r.Compacted(ctx, cfg, e)
			}
		}))
	}
	return set
}
