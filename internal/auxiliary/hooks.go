package auxiliary

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// watched holds per-attempt hook metadata, nil when no auxiliary hooks are active.
type watched struct {
	base    hooks.Auxiliary
	started time.Time
	route   provider.Route
}

// auxCall tracks the logical request ID and total attempts across retries and fallback routes.
type auxCall struct {
	id       string
	attempts int
}

type auxCallKey struct{}

// withAuxCall attaches a shared auxCall record to ctx for all attempts of one logical request.
func withAuxCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, auxCallKey{}, &auxCall{id: "aux-" + strings.ReplaceAll(uuid.NewString(), "-", "")})
}

// helping attaches helper task and request ID metadata to the turn context for downstream hooks.
func helping(ctx context.Context, task Task) context.Context {
	turn := hooks.TurnOf(ctx)
	turn.Helper = task.Name
	if record, _ := ctx.Value(auxCallKey{}).(*auxCall); record != nil {
		turn.Request = record.id
	}
	return hooks.WithTurn(ctx, turn)
}

// preCall fires pre_auxiliary_call for one attempt and returns hook state if pre or post hooks are registered.
func (c *Client) preCall(ctx context.Context, task Task, route provider.Route, call *provider.Request) *watched {
	record, _ := ctx.Value(auxCallKey{}).(*auxCall)
	if record == nil {
		record = &auxCall{id: "aux-" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	}
	retries := record.attempts
	record.attempts++
	h := c.Tasks.hooking()
	if !h.Has(c.Config, hooks.PreAuxiliaryCall) && !h.Has(c.Config, hooks.PostAuxiliaryCall) {
		return nil
	}
	turn := hooks.TurnOf(ctx)
	started := time.Now()
	w := &watched{started: started, route: route, base: hooks.Auxiliary{Session: turn.Session, Task: turn.Task, Turn: turn.ID, Platform: turn.Platform, Job: task.Name,
		ID: record.id, Retries: retries, Count: retries + 1, Model: call.Model, Provider: route.Provider, BaseURL: route.Shown(), Mode: string(route.Mode),
		Started: float64(started.UnixNano()) / 1e9, Messages: len(call.Messages), DataUse: slices.Clone(call.DataUse)}}
	if h.Has(c.Config, hooks.PreAuxiliaryCall) {
		chars := hooks.Chars(call.Messages)
		var limit *int
		if call.MaxTokens > 0 {
			limit = &call.MaxTokens
		}
		h.Fire(ctx, c.Config, hooks.AuxRequest{Auxiliary: w.base, Sent: hooks.Messages(call.Messages), System: hooks.System(call.Messages),
			Tools: len(call.Tools), Tokens: chars / 4, Chars: chars, MaxTokens: limit, Body: hooks.RequestView(c.Config, call)})
	}
	return w
}

// postCall fires post_auxiliary_call with attempt duration, usage, cost, and result or error.
func (c *Client) postCall(ctx context.Context, w *watched, call *provider.Request, response *provider.Response, err error) {
	h := c.Tasks.hooking()
	if w == nil || !h.Has(c.Config, hooks.PostAuxiliaryCall) {
		return
	}
	ended := time.Now()
	event := hooks.AuxResponse{Auxiliary: w.base, Finished: float64(ended.UnixNano()) / 1e9, Duration: max(ended.Sub(w.started).Seconds(), 0)}
	if err != nil {
		kind := failureType(err)
		event.Error, event.ErrorType = hooks.Optional(kind+": "+err.Error()), &kind
	} else if response != nil {
		message := response.Message
		event.Finish, event.Answering = hooks.Optional(response.FinishReason), hooks.Optional(cmp.Or(response.Model, call.Model))
		event.Usage, event.Body = hooks.UsageOf(response.Usage), hooks.ResponseView(c.Config, call.Model, response)
		event.Chars, event.ToolCalls = len([]rune(message.GetText())), len(message.GetToolCalls())
		if catalog := c.Tasks.catalog(); catalog != nil && response.Usage != nil {
			priced := catalog.Cost(ctx, c.Config, w.route, *response.Usage)
			event.Cost = hooks.Priced(priced.USD, priced.Parts, priced.Status, priced.Source)
		}
	}
	h.Fire(context.WithoutCancel(ctx), c.Config, event)
}

// failureType maps err to the error type label used by auxiliary hooks.
func failureType(err error) string {
	var late *timeout
	var failure *provider.APIError
	switch {
	case errors.As(err, &late), errors.Is(err, context.DeadlineExceeded):
		return "TimeoutError"
	case errors.Is(err, context.Canceled):
		return "CancelledError"
	case errors.As(err, &failure) && failure.Kind == provider.ErrNetwork:
		return "ConnectionError"
	case errors.As(err, &failure):
		return "APIError"
	}
	return "Exception"
}
