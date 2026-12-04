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

// The request is counted with its JSON schemas in the form it is sent with
func (s *shaped) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, s.client, Fitted(request))
}

func (l *looping) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, l.client, request)
}

// A count is asked once: what it stands in for is an estimate, never worth a wait
func (r *retried) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, r.client, request)
}

// A count readies nothing: a server is started and a model loaded for a request to it, never for a count, which the route as it is
// answers or refuses
func (p *prepared) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, p.client, request)
}

// A count is sent with the route's credential as it is, never renewed for it
func (k *kept) Count(ctx context.Context, request *provider.Request) (int, error) {
	return counted(ctx, k.client, request)
}
