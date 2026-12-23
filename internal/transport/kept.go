package transport

import (
	"cmp"
	"context"
	"errors"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Maximum credential recovery attempts per request.
const recoveries = 8

// kept wraps a client to refresh credentials or switch accounts via route.Keeper before any output streams.
type kept struct {
	registry *Registry
	mu       sync.Mutex
	client   provider.Client
}

func (k *kept) current() provider.Client {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.client
}

func (k *kept) Route() provider.Route {
	return k.current().Route()
}

func (k *kept) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	for attempt := 0; ; attempt++ {
		active := k.current()
		route := active.Route()
		if route.Keeper == nil {
			return active.Stream(ctx, request, fn)
		}
		streamed := false
		response, err := active.Stream(ctx, request, func(event provider.StreamEvent) error {
			streamed = streamed || event.Delivers()
			if fn == nil {
				return nil
			}
			return fn(event)
		})
		failure, refused := errors.AsType[*provider.APIError](err)
		if err == nil || !refused || streamed || ctx.Err() != nil || attempt >= recoveries {
			return response, err
		}
		next, ok := route.Keeper.Recover(ctx, failure)
		if !ok {
			return response, err
		}
		client, made := k.registry.wrapped(next)
		if made != nil {
			return response, err
		}
		if next.Account == route.Account && fn != nil {
			_ = fn(provider.StreamEvent{Kind: provider.EventStatus, Text: k.renewed(route, failure)})
		}
		if next.Model != route.Model {
			copied := *request
			copied.Model = next.Model
			request = &copied
		}
		k.mu.Lock()
		k.client = client
		k.mu.Unlock()
	}
}

// renewed returns the status notice shown when credentials are refreshed after an auth failure.
func (k *kept) renewed(route provider.Route, failure *provider.APIError) string {
	reason := "stale"
	if failure.StatusCode == 401 || failure.Kind == provider.ErrAuth {
		reason = "unauthorized"
	}
	var spec provider.Spec
	if k.registry.host != nil && k.registry.host.providers != nil {
		spec, _ = k.registry.host.providers.RouteSpec(route)
	}
	if spec.RefreshNotice != nil {
		if notice := spec.RefreshNotice(reason); notice != "" {
			return notice
		}
	}
	name := cmp.Or(spec.DisplayName, spec.Name, route.Provider)
	if reason == "unauthorized" {
		return name + " rejected the credentials; renewed and retrying."
	}
	return name + " rejected expired credentials; renewed and retrying."
}
