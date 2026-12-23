package nemorelay

import (
	"context"
	"net/http"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

type wire struct {
	runtimes *runtimes.Runtimes
}

func registerTransport(registry *transport.Registry, rt *runtimes.Runtimes) {
	registry.Register(wire{runtimes: rt})
}

func (wire) Factories() map[provider.APIMode]provider.Factory { return nil }

// Exchange routes outbound model HTTP requests through the profile's NeMo Relay plugin pipeline when enabled.
func (w wire) Exchange(ctx context.Context, exchange *transport.Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	return w.runtimes.Exchange(ctx, exchange, send)
}
