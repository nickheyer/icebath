package transport

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// ReplayedTokens returns per-message replayed reasoning token costs from client if it implements provider.ReplayCost,
// aligned with request.Messages, or nil if unsupported.
func ReplayedTokens(ctx context.Context, client provider.Client, request *provider.Request) []int {
	if client == nil || request == nil {
		return nil
	}
	if cost, ok := client.(provider.ReplayCost); ok {
		return cost.Replayed(ctx, request)
	}
	return nil
}

func (s *shaped) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, s.client, Fitted(request))
}

func (s *scrubbed) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, s.client, request)
}

func (l *looping) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, l.client, request)
}

func (r *retried) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, r.client, request)
}

func (p *prepared) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, p.client, request)
}

func (k *kept) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, k.client, request)
}

func (e *exchanged) Replayed(ctx context.Context, request *provider.Request) []int {
	return ReplayedTokens(ctx, e.current(), request)
}
