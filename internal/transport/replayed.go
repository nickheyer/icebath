package transport

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// ReplayedTokens returns the tokens of reasoning each message of the request replays as the wire of the client underneath would send it,
// through every client the transport wraps it in, aligned with request.Messages. nil when that wire prices no replayed reasoning, and for
// no client or no request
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
