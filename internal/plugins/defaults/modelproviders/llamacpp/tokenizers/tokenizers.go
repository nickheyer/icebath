package tokenizers

import (
	"context"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
)

// files resolves local GGUF tokenizer and chat template sources for llama.cpp routes.
type files struct {
	engine *engine.Engine

	mu sync.Mutex
	// Cached model file paths reported by user-run servers, keyed by base URL and model.
	served map[string]served
	// Keys currently being queried in the background.
	asking map[string]bool
}

// served caches a model file path returned by a local server.
type served struct {
	path string
	at   time.Time
}

// servedFor is the cache TTL for server-reported model paths.
const servedFor = 5 * time.Minute

func Register(registry *tokenizers.Registry, e *engine.Engine) {
	registry.Register(&files{engine: e, served: map[string]served{}, asking: map[string]bool{}})
}

// Tokenizers returns GGUF tokenizer paths for managed or local unmanaged llama.cpp routes.
func (f *files) Tokenizers(_ context.Context, cfg *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != llamacppconfig.Name {
		return nil
	}
	if route.BaseURL == "" || f.engine.Managed(route.BaseURL) {
		model, ok := f.engine.Model(route.Model)
		if !ok || model.Problem != "" {
			return nil
		}
		return []tokenizers.Source{{Path: model.Path, Chat: tokenizers.Template}}
	}
	if !loopback(route.BaseURL) {
		return nil
	}
	key := strings.TrimRight(route.BaseURL, "/") + "|" + route.Model
	f.mu.Lock()
	known, ok := f.served[key]
	if (!ok || time.Since(known.at) > servedFor) && !f.asking[key] {
		f.asking[key] = true
		go f.ask(cfg, route, key)
	}
	f.mu.Unlock()
	if known.path == "" {
		return nil
	}
	return []tokenizers.Source{{Path: known.path, Chat: tokenizers.Template}}
}

// ask queries /props on a local server to resolve the loaded GGUF model path.
func (f *files) ask(cfg *config.Config, route provider.Route, key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1")
	headers := map[string]string{"User-Agent": provider.UserAgent("icebath")}
	for name, value := range route.ModelsKeyForm().Headers(route.APIKey) {
		headers[name] = value
	}
	path := ""
	if data, err := models.GetJSON(ctx, cfg, root+"/props?model="+url.QueryEscape(route.Model), 3*time.Second, headers); err == nil {
		props, _ := data.(map[string]any)
		if p, _ := props["model_path"].(string); p != "" {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				path = p
			}
		}
	}
	f.mu.Lock()
	f.served[key] = served{path: path, at: time.Now()}
	delete(f.asking, key)
	f.mu.Unlock()
}

// loopback reports whether base points to a loopback address.
func loopback(base string) bool {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
