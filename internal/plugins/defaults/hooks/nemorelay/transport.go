package nemorelay

import (
	"context"
	"net/http"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

type wire struct {
	runtimes *runtimes.Runtimes
}

func registerTransport(registry *transport.Registry, rt *runtimes.Runtimes) {
	registry.Register(wire{runtimes: rt})
}

func (wire) Factories() map[provider.APIMode]provider.Factory { return nil }

// Every model request a session of a profile with NeMo Relay on sends over HTTP goes through the model pipeline of its plugins, which may
// change it, refuse it, answer in its place and change what comes back. A request of a profile with Relay off goes as it is
func (w wire) Exchange(ctx context.Context, exchange *transport.Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	return w.runtimes.Exchange(ctx, exchange, send)
}
