package tokenizers

import (
	"context"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

// The tokenizers of the local models: the GGUF file each carries its tokenizer and chat template in
type files struct {
	engine *engine.Engine

	mu sync.Mutex
	// What a server a person runs on this computer said of the file of each of its models, by address and model
	served map[string]served
	// Addresses and models being asked now
	asking map[string]bool
}

// The file a server said a model is loaded from, empty when it said none, and when it was asked
type served struct {
	path string
	at   time.Time
}

// How long what a server said of a model's file is trusted before it is asked again
const servedFor = 5 * time.Minute

func Register(registry *tokenizers.Registry, e *engine.Engine) {
	registry.Register(&files{engine: e, served: map[string]served{}, asking: map[string]bool{}})
}

// The model file of the route: of the folder for icebath's own server, the one a llama.cpp server a person runs on this computer says it
// loaded, learned in the background so a count never waits on the server; nothing for a server of another computer, whose files are
// not here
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

// Asks a server a person runs which file the route's model is loaded from, as llama.cpp's /props tells it
func (f *files) ask(cfg *config.Config, route provider.Route, key string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1")
	headers := map[string]string{"User-Agent": provider.UserAgent("icebath-cli")}
	if apiKey := strings.TrimSpace(route.APIKey); apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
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

// Whether an address is of this computer, where the files a server names are the files icebath reads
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
