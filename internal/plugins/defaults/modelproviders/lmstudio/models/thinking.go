package models

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long options found empty are kept before LM Studio is asked again. Options it published are kept
const optionsTTL = time.Minute

// Reasoning options LM Studio publishes for its models, by server and model, the options it published kept
type reasoning struct {
	mu       sync.Mutex
	held     map[string][]string
	listings *listings
}

// Reasoning options of every model of a server's listing, by the model's key and by its id, read once for all of them: kept a minute for
// each address and key, one read of each at a time, and taken from the read the list of models made when it made one
type listings struct {
	reads models.Reads[map[string][]string]
}

// Name of the listing of the route's server
func (l *listings) key(route provider.Route) string {
	return route.BaseURL + "\x00" + models.Identity(route.APIKey)
}

// Keeps the options of the listing the list of models read of the route's server
func (l *listings) keep(route provider.Route, data any) {
	l.reads.Keep(l.key(route), optionsOf(data), optionsTTL)
}

// Options of every model of the route's server as its listing gives them, read through the proxy of the profile when none is kept; none
// when it can't be read
func (l *listings) options(ctx context.Context, cfg *config.Config, route provider.Route) map[string][]string {
	return l.reads.Get(ctx, l.key(route), false, func(ctx context.Context) (map[string][]string, time.Duration) {
		root := models.LMStudioRoot(route.BaseURL)
		if root == "" {
			return nil, optionsTTL
		}
		headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
		if token := strings.TrimSpace(route.APIKey); token != "" {
			headers["Authorization"] = "Bearer " + token
		}
		data, err := models.GetJSON(ctx, cfg, root+"/api/v1/models", 5*time.Second, headers)
		if err != nil {
			return nil, optionsTTL
		}
		return optionsOf(data), optionsTTL
	})
}

// Answered by the listing registered beside it
func (r *reasoning) Models(context.Context, *config.Config, provider.Route) ([]string, bool) {
	return nil, false
}

// Options the model publishes for reasoning, and whether it takes reasoning at all: an option other than off
func (r *reasoning) Thinking(ctx context.Context, env *models.Env) (provider.Thinking, bool) {
	if env.Route.Spec != lmstudioconfig.Name {
		return provider.Thinking{}, false
	}
	values := r.options(ctx, env.Config, env.Route)
	thinking := provider.Thinking{Efforts: values, Known: true}
	for _, option := range values {
		thinking.Takes = thinking.Takes || option != "" && option != "off"
	}
	return thinking, true
}

// Reasoning options of the route's model from LM Studio's listing, read through the proxy of the profile. Empty when it publishes none or
// can't be read
func (r *reasoning) options(ctx context.Context, cfg *config.Config, route provider.Route) []string {
	key := route.Model + "\x00" + route.BaseURL
	r.mu.Lock()
	held, ok := r.held[key]
	r.mu.Unlock()
	if ok {
		return held
	}
	values, listed := r.listings.options(ctx, cfg, route)[route.Model]
	if !listed {
		values = []string{}
	}
	if len(values) > 0 {
		r.mu.Lock()
		r.held[key] = values
		r.mu.Unlock()
	}
	return values
}

// Reasoning options a listing gives each model, in lower case, by the model's key and by its id, the first model of either taking it
func optionsOf(data any) map[string][]string {
	document, _ := data.(map[string]any)
	entries, ok := document["data"].([]any)
	if !ok {
		entries, _ = document["models"].([]any)
	}
	out := map[string][]string{}
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		capabilities, _ := entry["capabilities"].(map[string]any)
		reasoning, _ := capabilities["reasoning"].(map[string]any)
		allowed, _ := reasoning["allowed_options"].([]any)
		values := []string{}
		for _, option := range allowed {
			if text, ok := option.(string); ok {
				values = append(values, strings.ToLower(strings.TrimSpace(text)))
			}
		}
		key, _ := entry["key"].(string)
		id, _ := entry["id"].(string)
		for _, name := range []string{key, id} {
			if _, taken := out[name]; !taken {
				out[name] = values
			}
		}
	}
	return out
}
