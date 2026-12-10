package transport

import (
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// pricedHost is a models host of the test's own that learned the price of an image for some routes, keyed by the model and the address,
// and keeps every route it was asked the price for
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

// A wire sizes the request it sends at the price of an image its route's model learned: the size of a body of two pictures moves by the
// difference for each picture once the model learned a price, a model the request names in place of the route's own is priced as that
// model learned, and with nothing learned, no models host or no settings to ask it under, each picture costs the default (owner's item 4;
// upstream agent/image_token_cost.py, the learned price of the route read at every estimate)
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
		// host is nil for no models host, cfg false for no settings
		host  bool
		cfg   bool
		model string
		route provider.Route
		image int
		// The host is asked the price
		asks bool
	}{
		{name: "the route's model learned a price", host: true, cfg: true, route: route, image: 4000, asks: true},
		{name: "the request names a model that learned another", host: true, cfg: true, model: "big-1", route: route, image: 900, asks: true},
		{name: "the model learned nothing", host: true, cfg: true, route: provider.Route{Provider: "acme", Model: "slow-1",
			BaseURL: route.BaseURL}, image: provider.ImageTokens, asks: true},
		{name: "the same model at another address", host: true, cfg: true, route: provider.Route{Provider: "acme", Model: "fast-1",
			BaseURL: "https://eu.acme.test/v1"}, image: provider.ImageTokens, asks: true},
		{name: "no models host", cfg: true, route: route, image: provider.ImageTokens},
		{name: "no settings", host: true, route: route, image: provider.ImageTokens},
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
				t.Errorf("the request's model is priced %d tokens an image, not %d", known.Image, c.image)
			}
			if got, want := known.Tokens(body), flat+2*(c.image-provider.ImageTokens); got != want {
				t.Errorf("a body of two pictures came to %d tokens, not %d", got, want)
			}
			host.mu.Lock()
			asked := host.asked
			host.mu.Unlock()
			if (len(asked) > 0) != c.asks {
				t.Errorf("the models host was asked the price for %v; asked: %v", asked, c.asks)
			}
		})
	}
}
