package transport

import (
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// pricedHost is a test Knower stub with preconfigured per-route image token costs that records queries.
type pricedHost struct {
	*knownHost
	prices map[string]int
	mu     sync.Mutex
	asked  []string
}

func (h *pricedHost) ImageCost(_ *config.Config, route provider.Route) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, route.Model+"@"+route.BaseURL)
	cost, ok := h.prices[route.Model+"@"+route.BaseURL]
	return cost, ok
}

// Requests size image tokens using the route model's learned cost, overriding the model when specified,
// and fall back to provider.ImageTokens when unlearned or when host/config is missing.
func TestAWireSizesItsRequestAtTheLearnedImagePrice(t *testing.T) {
	t.Parallel()
	data := "data:image/png;base64,iVBORw0KGgo="
	body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "Which of these is newer?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": data}},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": data}}}}}}
	flat := Tokens(body, provider.ImageTokens)
	route := provider.Route{Provider: "acme", Model: "fast-1", BaseURL: "https://api.acme.test/v1"}
	learned := map[string]int{"fast-1@" + route.BaseURL: 4000, "big-1@" + route.BaseURL: 900}
	for _, c := range []struct {
		name string
		// host=false omits Knower; cfg=false omits config.Config.
		host  bool
		cfg   bool
		model string
		route provider.Route
		image int
		// Whether Knower.ImageCost is expected to be queried.
		asks bool
	}{
		{name: "route model has learned price", host: true, cfg: true, route: route, image: 4000, asks: true},
		{name: "request overrides model with learned price", host: true, cfg: true, model: "big-1", route: route, image: 900, asks: true},
		{name: "model has no learned price", host: true, cfg: true, route: provider.Route{Provider: "acme", Model: "slow-1",
			BaseURL: route.BaseURL}, image: provider.ImageTokens, asks: true},
		{name: "same model at different base URL", host: true, cfg: true, route: provider.Route{Provider: "acme", Model: "fast-1",
			BaseURL: "https://eu.acme.test/v1"}, image: provider.ImageTokens, asks: true},
		{name: "nil Knower host", cfg: true, route: route, image: provider.ImageTokens},
		{name: "nil config", host: true, route: route, image: provider.ImageTokens},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			host := &pricedHost{knownHost: newKnown(provider.Facts{}), prices: learned}
			var knower Knower
			if c.host {
				knower = host
			}
			var cfg *config.Config
			if c.cfg {
				cfg = config.New(t.TempDir())
			}
			known := Know(t.Context(), knower, cfg, c.route, c.model)
			if known.Image != c.image {
				t.Errorf("known.Image = %d, want %d", known.Image, c.image)
			}
			if got, want := known.Tokens(body), flat+2*(c.image-provider.ImageTokens); got != want {
				t.Errorf("known.Tokens(body) = %d, want %d", got, want)
			}
			host.mu.Lock()
			asked := host.asked
			host.mu.Unlock()
			if (len(asked) > 0) != c.asks {
				t.Errorf("asked ImageCost for %v; want asked=%v", asked, c.asks)
			}
		})
	}
}
