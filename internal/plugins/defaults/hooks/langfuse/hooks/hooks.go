package hooks

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
)

type points struct {
	traces *traces.Traces
}

func Register(registry *hooks.Registry, traced *traces.Traces) {
	registry.Register(points{traces: traced})
}

// Callbacks of the profile on every point a trace is made from, none while the profile sends no traces, so nothing builds a payload for
// them then. Each notes what happened in memory alone and never fails, so a tool call is never blocked because of a trace
func (p points) Hooks(cfg *config.Config) []hooks.Hook {
	target := traces.Of(cfg)
	if !target.On {
		return nil
	}
	t := p.traces
	on := func(point string, note func(ctx context.Context, event hooks.Event)) hooks.Hook {
		return hooks.Hook{Point: point, Name: "langfuse[" + point + "]", Owner: "langfuse",
			Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
				defer func() {
					if fault := recover(); fault != nil {
						log.Warn().Str("point", point).Interface("panic", fault).Msg("Langfuse could not note what happened, so the trace leaves it out")
					}
				}()
				note(ctx, event)
				return nil, nil
			}}
	}
	return []hooks.Hook{
		on(hooks.PreLLMCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Prompt); ok {
				t.Prompted(ctx, cfg, target, e)
			}
		}),
		on(hooks.PreAPIRequest, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIRequest); ok {
				t.Requested(ctx, cfg, target, e)
			}
		}),
		on(hooks.PostAPIRequest, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIResponse); ok {
				t.Answered(ctx, cfg, target, e)
			}
		}),
		on(hooks.APIRequestError, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.APIError); ok {
				t.Failed(ctx, cfg, target, e)
			}
		}),
		on(hooks.PreToolCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.ToolCall); ok {
				t.ToolStarted(ctx, cfg, target, e)
			}
		}),
		on(hooks.PostToolCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.ToolDone); ok {
				t.ToolDone(ctx, cfg, target, e)
			}
		}),
		on(hooks.PostLLMCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Answered); ok {
				t.Replied(ctx, cfg, target, e)
			}
		}),
		on(hooks.SessionEnd, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.TurnEnded); ok {
				t.Ended(ctx, cfg, target, e)
			}
		}),
		on(hooks.SessionFinalize, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.Finalized); ok {
				t.Finalized(ctx, cfg, target, e)
			}
		}),
		on(hooks.SubagentStart, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.SubagentStarted); ok {
				t.SubagentStarted(ctx, cfg, target, e)
			}
		}),
		on(hooks.SubagentStop, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.SubagentStopped); ok {
				t.SubagentStopped(ctx, cfg, target, e)
			}
		}),
		on(hooks.PreAuxiliaryCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.AuxRequest); ok {
				t.HelperAsked(ctx, cfg, target, e)
			}
		}),
		on(hooks.PostAuxiliaryCall, func(ctx context.Context, event hooks.Event) {
			if e, ok := event.(hooks.AuxResponse); ok {
				t.HelperAnswered(ctx, cfg, target, e)
			}
		}),
	}
}
