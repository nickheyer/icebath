package transport

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// counted queries client for the request token count, returning provider.ErrNoCount if unsupported.
func counted(ctx context.Context, client provider.Client, request *provider.Request) (int, error) {
	if counter, ok := client.(provider.Counter); ok {
		return counter.Count(ctx, request)
	}
	return 0, provider.ErrNoCount
}

// Wired estimates request tokens from the serialized payload when it omits earlier session messages.
type Wired interface {
	Wired(ctx context.Context, request *provider.Request) (int, bool)
}

// WiredTokens returns a wire-level token estimate for request if client implements Wired.
func WiredTokens(ctx context.Context, client provider.Client, request *provider.Request) (int, bool) {
	if request == nil {
		return 0, false
	}
	if wired, ok := client.(Wired); ok {
		return wired.Wired(ctx, request)
	}
	return 0, false
}

// Count counts tokens using schemas fitted for transport.
func (s *shaped) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, s.client, Fitted(request))
}

// Wired estimates tokens using schemas fitted for transport.
func (s *shaped) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, s.client, Fitted(request))
}

func (l *looping) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, l.client, request)
}

func (l *looping) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, l.client, request)
}

// Count bypasses retries because token counting is a single-shot estimate.
func (r *retried) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, r.client, request)
}

func (r *retried) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, r.client, request)
}

// Count skips lazy route preparation and queries the current client directly.
func (p *prepared) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, p.current(), request)
}

// Wired skips lazy route preparation and estimates tokens locally.
func (p *prepared) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, p.current(), request)
}

// Count sends the request with the current credential without refreshing it.
func (k *kept) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, k.current(), request)
}

func (k *kept) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, k.current(), request)
}

// Wired runs locally without calling the provider or refreshing credentials.
func (e *exchanged) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, e.current(), request)
}
