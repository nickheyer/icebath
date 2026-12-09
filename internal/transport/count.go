package transport

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// The count the provider of the client underneath gives of a request, as the request would be sent. ErrNoCount when its wire counts none
func counted(ctx context.Context, client provider.Client, request *provider.Request) (int, error) {
	if counter, ok := client.(provider.Counter); ok {
		return counter.Count(ctx, request)
	}
	return 0, provider.ErrNoCount
}

// Client whose wire estimates a request's tokens from the body it would send, where that body holds less than the session's messages,
// such as one that replays only what follows the provider's last compaction checkpoint. false when the body it sends holds them all
type Wired interface {
	Wired(ctx context.Context, request *provider.Request) (int, bool)
}

// Rough tokens of the request as the wire of the client underneath would send it, through every client the transport wraps it in. false
// when that wire gives no such estimate, and for no client or no request
func WiredTokens(ctx context.Context, client provider.Client, request *provider.Request) (int, bool) {
	if request == nil {
		return 0, false
	}
	if wired, ok := client.(Wired); ok {
		return wired.Wired(ctx, request)
	}
	return 0, false
}

// The request is counted with its JSON schemas in the form it is sent with
func (s *shaped) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, s.client, Fitted(request))
}

// The request is estimated with its JSON schemas in the form it is sent with
func (s *shaped) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, s.client, Fitted(request))
}

func (l *looping) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, l.client, request)
}

func (l *looping) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, l.client, request)
}

// A count is asked once: what it stands in for is an estimate, never worth a wait
func (r *retried) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, r.client, request)
}

func (r *retried) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, r.client, request)
}

// A count readies nothing: a server is started and a model loaded for a request to it, never for a count, which the route as it is
// answers or refuses
func (p *prepared) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, p.client, request)
}

// An estimate readies nothing either: the wire builds the body it would send and sends nothing
func (p *prepared) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, p.client, request)
}

// A count is sent with the route's credential as it is, never renewed for it
func (k *kept) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, k.client, request)
}

func (k *kept) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, k.client, request)
}

// An estimate goes out to no provider, so no registrant that stands on the wire sees it and no credential is asked for it
func (e *exchanged) Wired(ctx context.Context, request *provider.Request) (int, bool) {
	return WiredTokens(ctx, e.current(), request)
}
