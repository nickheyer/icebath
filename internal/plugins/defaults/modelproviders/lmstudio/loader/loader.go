// Package loader preloads LM Studio models before requests and unloads idle instances.
package loader

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	lmstudioconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	lmstudiomodels "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Cache TTL for assuming a previously seen loaded model remains loaded.
	known = 30 * time.Second
	// Timeout for listing LM Studio models.
	listWait = 10 * time.Second
	// Timeout for unloading an LM Studio model.
	unloadWait = 30 * time.Second
	// Interval between progress updates during a model load.
	tell = 2 * time.Second
	// Maximum response body bytes read from LM Studio.
	answerLimit = 16 << 20
)

// Load and unload outcome labels for monitoring.
const (
	Loaded   = "loaded"
	Room     = "room"
	Failed   = "failed"
	Clamped  = "clamped"
	Idle     = "idle"
	Released = "released"
)

// Loader manages LM Studio model preloading, per-model serialization, and idle unloading.
type Loader struct {
	providers *provider.Registry
	mu        sync.Mutex
	// Cache expiration timestamps keyed by server and model.
	loaded map[string]time.Time
	// Per-model load mutexes keyed by server and model.
	loading map[string]*sync.Mutex
	// Active model instances loaded by this process.
	held map[string]*instance
	// Load and unload counters by outcome.
	loads, unloads map[string]int
}

func New(providers *provider.Registry) *Loader {
	return &Loader{providers: providers, loaded: map[string]time.Time{}, loading: map[string]*sync.Mutex{}, held: map[string]*instance{},
		loads: map[string]int{}, unloads: map[string]int{}}
}

// settings returns the LM Studio provider instance's configuration view.
func (l *Loader) settings(cfg *config.Config, id string) config.View {
	if l.providers != nil {
		if instance, ok := l.providers.Instance(cfg, id); ok {
			return instance.Settings
		}
	}
	return cfg.View(providerconfig.Key).View(cmp.Or(id, lmstudioconfig.Name)).Within()
}

// instance tracks a model instance loaded by icebath.
type instance struct {
	server *server
	// Model key and LM Studio instance ID.
	model, id string
	// Loaded context length in tokens, or 0 if unknown.
	window int
	// Load and last-used timestamps.
	loadedAt, usedAt time.Time
	// Configured idle timeout and active expiration timer.
	idle  time.Duration
	timer *time.Timer
}

// Held describes a model instance currently managed by Loader.
type Held struct {
	Server, Model string
	Context       int
	Loaded, Used  time.Time
	// Idle unload timeout, or 0 if disabled.
	Idle time.Duration
}

// Held returns snapshots of all managed model instances, sorted by server and model.
func (l *Loader) Held() []Held {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Held
	for _, key := range slices.Sorted(maps.Keys(l.held)) {
		i := l.held[key]
		out = append(out, Held{Server: i.server.shown, Model: i.model, Context: i.window, Loaded: i.loadedAt, Used: i.usedAt, Idle: i.idle})
	}
	return out
}

// Tallies returns copies of the load and unload outcome counters.
func (l *Loader) Tallies() (map[string]int, map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.loads), maps.Clone(l.unloads)
}

// Prepare ensures the target model is loaded in LM Studio before sending a request unless Load models is set to On demand.
func (l *Loader) Prepare(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request,
	emit provider.StreamFunc) (provider.Route, error) {
	model := route.Model
	if request != nil && request.Model != "" {
		model = request.Model
	}
	root := lmstudiomodels.Root(route.BaseURL)
	view := l.settings(cfg, route.Provider)
	if model == "" || root == "" || strings.EqualFold(strings.TrimSpace(view.GetString(lmstudioconfig.Load)), lmstudioconfig.First) {
		return route, nil
	}
	key := root + "\x00" + model
	l.touch(view, key)
	if l.fresh(key) {
		return route, nil
	}
	lock := l.lock(key)
	lock.Lock()
	defer lock.Unlock()
	if l.fresh(key) {
		return route, nil
	}
	s := &server{root: root, shown: lmstudiomodels.Root(route.Shown()), key: route.APIKey, form: route.ModelsKeyForm(), env: cfg.Getenv}
	said := false
	wait := func(text string) {
		said = said || text != ""
		_ = emit(provider.StreamEvent{Kind: provider.EventWait, Text: text})
	}
	defer func() {
		if said {
			wait("")
		}
	}()
	if err := l.ensure(ctx, view, s, model, key, wait); err != nil {
		if ctx.Err() != nil {
			return route, ctx.Err()
		}
		return route, err
	}
	return route, nil
}

// ensure verifies model availability in LM Studio and loads it if not already loaded.
func (l *Loader) ensure(ctx context.Context, view config.View, s *server, model, key string, wait func(string)) error {
	listed, status, err := s.list(ctx)
	switch {
	case status == http.StatusNotFound:
		// Older LM Studio versions without /api/v1/models load on demand when the request arrives.
		log.Debug().Str("server", s.shown).Msg("LM Studio /api/v1/models unavailable, relying on on-demand loading")
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return refusal(model, fmt.Sprintf("LM Studio at %s rejected the API key. Update the key in /providers.", s.shown), provider.ErrAuth)
	case err != nil:
		return refusal(model, fmt.Sprintf("LM Studio did not respond at %s: %s. Start the server in LM Studio (Developer -> Start server) or "+
			"check the URL in /providers.", s.shown, httpx.Unaddressed(err)), provider.ErrNetwork)
	}
	entry := find(listed, model)
	if entry == nil {
		return refusal(model, fmt.Sprintf("Model %s not found in LM Studio. Download it in LM Studio or select another model with /model.", model),
			provider.ErrModelNotFound)
	}
	// Skip loading if an instance is already loaded or if the server does not report loaded_instances.
	if instances, listsThem := entry["loaded_instances"].([]any); !listsThem || len(instances) > 0 {
		l.know(key)
		return nil
	}
	options := l.options(view, entry, model, wait)
	name := cmp.Or(cast.ToString(entry["display_name"]), model)
	size := ""
	if weight := cast.ToFloat64(entry["size_bytes"]); weight > 0 {
		size = ", " + strs.Size(weight)
	}
	loaded, words, err := s.load(ctx, view, model, options, func(spent time.Duration) {
		text := "Loading " + name + size + " in LM Studio"
		if spent >= time.Second {
			text += ", " + strs.Span(spent.Truncate(time.Second)) + " so far"
		}
		wait(text + "...")
	})
	if err != nil && words != "" {
		others := othersLoaded(listed, model)
		if len(others) > 0 && view.GetBool(lmstudioconfig.MakeRoom) {
			for _, other := range others {
				wait("Unloading " + other.model + " from LM Studio to make room for " + name + "...")
				if failed := s.unload(ctx, other.id); failed != nil {
					log.Warn().Str("model", other.model).Err(failed).Msg("Failed to unload LM Studio model to free memory")
					continue
				}
				l.released(s.root+"\x00"+other.model, Room)
			}
			l.count(Room)
			loaded, words, err = s.load(ctx, view, model, options, func(spent time.Duration) {
				wait("Loading " + name + size + " in LM Studio, " + strs.Span(spent.Truncate(time.Second)) + " so far...")
			})
		} else if len(others) > 0 && err != nil {
			names := make([]string, len(others))
			for i, other := range others {
				names[i] = other.model
			}
			l.count(Failed)
			return refusal(model, fmt.Sprintf("LM Studio failed to load %s: %s Currently loaded: %s. Unload them in LM Studio or enable "+
				"\"Unload other models\" in /providers.", model, strs.Sentence(words), strs.And(names)), provider.ErrServer)
		}
	}
	if err != nil {
		l.count(Failed)
		if words == "" {
			words = httpx.Unaddressed(err).Error()
		}
		return refusal(model, fmt.Sprintf("LM Studio failed to load %s: %s Check the model in LM Studio or select another with /model.", model,
			strs.Sentence(words)), provider.ErrServer)
	}
	l.count(Loaded)
	l.know(key)
	l.hold(view, key, s, model, loaded)
	log.Info().Str("model", model).Int("context", loaded.window).Msg("Loaded LM Studio model")
	return nil
}

// options builds the /api/v1/models/load payload from provider settings, clamping context length if needed.
func (l *Loader) options(view config.View, entry map[string]any, model string, wait func(string)) map[string]any {
	out := map[string]any{"model": model, "echo_load_config": true}
	if asked := view.GetInt(lmstudioconfig.Context); asked > 0 {
		if most := cast.ToInt(entry["max_context_length"]); most > 0 && asked > most {
			wait(fmt.Sprintf("%s supports at most %s tokens. Loading with %s instead of Context size (%s).", model, strs.Thousands(most),
				strs.Thousands(most), strs.Thousands(asked)))
			l.count(Clamped)
			asked = most
		}
		out["context_length"] = asked
	}
	switch strings.ToLower(strings.TrimSpace(view.GetString(lmstudioconfig.FlashAttention))) {
	case lmstudioconfig.On:
		out["flash_attention"] = true
	case lmstudioconfig.Off:
		out["flash_attention"] = false
	}
	switch strings.ToLower(strings.TrimSpace(view.GetString(lmstudioconfig.KVCache))) {
	case lmstudioconfig.GPU:
		out["offload_kv_cache_to_gpu"] = true
	case lmstudioconfig.CPU:
		out["offload_kv_cache_to_gpu"] = false
	}
	if n := view.GetInt(lmstudioconfig.BatchSize); n > 0 {
		out["eval_batch_size"] = n
	}
	if n := view.GetInt(lmstudioconfig.Experts); n > 0 {
		out["num_experts"] = n
	}
	return out
}

// refusal constructs a non-retriable API error with fallback enabled.
func refusal(model, text string, kind provider.ErrorKind) error {
	no, yes := false, true
	return &provider.APIError{Provider: lmstudioconfig.Title, Model: model, Kind: kind, Message: text, Own: true, Retry: &no, Fallback: &yes}
}

// fresh reports whether key is within its cached loaded TTL.
func (l *Loader) fresh(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Now().Before(l.loaded[key])
}

// know marks key as loaded for the known TTL.
func (l *Loader) know(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded[key] = time.Now().Add(known)
}

// lock returns the per-model load mutex for key.
func (l *Loader) lock(key string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	lock, ok := l.loading[key]
	if !ok {
		lock = &sync.Mutex{}
		l.loading[key] = lock
	}
	return lock
}

func (l *Loader) count(outcome string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loads[outcome]++
}

// hold records a newly loaded instance and arms its idle-unload timer.
func (l *Loader) hold(view config.View, key string, s *server, model string, loaded instance) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if was := l.held[key]; was != nil && was.timer != nil {
		was.timer.Stop()
	}
	i := &loaded
	i.server, i.model, i.loadedAt, i.usedAt = s, model, time.Now(), time.Now()
	l.held[key] = i
	l.arm(key, i, view.GetDuration(lmstudioconfig.UnloadAfter))
}

// touch updates the last-used timestamp and refreshes the idle timer for key.
func (l *Loader) touch(view config.View, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := l.held[key]; i != nil {
		i.usedAt = time.Now()
		l.arm(key, i, view.GetDuration(lmstudioconfig.UnloadAfter))
	}
}

// arm configures or clears the idle-unload timer for i. Caller must hold l.mu.
func (l *Loader) arm(key string, i *instance, idle time.Duration) {
	i.idle = idle
	if i.timer != nil {
		i.timer.Stop()
		i.timer = nil
	}
	if idle <= 0 || i.id == "" {
		return
	}
	i.timer = time.AfterFunc(idle, func() { l.expire(key, i) })
}

// expire unloads an idle instance when its timeout elapses without new requests.
func (l *Loader) expire(key string, i *instance) {
	l.mu.Lock()
	if l.held[key] != i {
		l.mu.Unlock()
		return
	}
	if left := i.idle - time.Since(i.usedAt); left > 0 {
		i.timer = time.AfterFunc(left, func() { l.expire(key, i) })
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), unloadWait)
	defer cancel()
	if err := i.server.unload(ctx, i.id); err != nil {
		log.Warn().Str("model", i.model).Err(err).Msg("Failed to unload idle LM Studio model")
	}
	l.released(key, Idle)
}

// released removes tracking state for key and increments the unload counter.
func (l *Loader) released(key, why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := l.held[key]; i != nil && i.timer != nil {
		i.timer.Stop()
	}
	delete(l.held, key)
	delete(l.loaded, key)
	l.unloads[why]++
}

// Close unloads all managed instances that have an idle timeout configured.
func (l *Loader) Close() error {
	l.mu.Lock()
	held := maps.Clone(l.held)
	l.mu.Unlock()
	var errs []error
	for key, i := range held {
		if i.idle <= 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), unloadWait)
		err := i.server.unload(ctx, i.id)
		cancel()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		l.released(key, Released)
	}
	return errors.Join(errs...)
}

// server encapsulates connection details for an LM Studio instance.
type server struct {
	root, shown, key string
	// Authentication header formatter.
	form provider.KeyHeader
	env  httpx.Env
}

// list fetches the /api/v1/models catalog from LM Studio.
func (s *server) list(ctx context.Context) ([]any, int, error) {
	answer, status, err := s.call(ctx, http.MethodGet, "/api/v1/models", nil, listWait)
	if err != nil {
		return nil, status, err
	}
	listed, ok := answer["models"].([]any)
	if !ok {
		return nil, status, errors.New("unreadable LM Studio model list response")
	}
	return listed, status, nil
}

// load sends a model load request and invokes spent periodically until completion.
func (s *server) load(ctx context.Context, view config.View, model string, options map[string]any, spent func(time.Duration)) (instance,
	string, error) {
	type result struct {
		answer map[string]any
		err    error
	}
	done := make(chan result, 1)
	limit := cmp.Or(view.GetDuration(lmstudioconfig.LoadWait), 2*time.Minute)
	started := time.Now()
	go func() {
		answer, _, err := s.call(ctx, http.MethodPost, "/api/v1/models/load", options, limit)
		done <- result{answer, err}
	}()
	spent(0)
	tick := time.NewTicker(tell)
	defer tick.Stop()
	for {
		select {
		case got := <-done:
			if got.err != nil {
				return instance{}, said(got.err), got.err
			}
			loaded := instance{id: cast.ToString(got.answer["instance_id"])}
			if applied, ok := got.answer["load_config"].(map[string]any); ok {
				loaded.window = cast.ToInt(applied["context_length"])
			}
			if loaded.window == 0 {
				// Fall back to /api/v1/models when load_config omits context_length.
				if listed, _, err := s.list(ctx); err == nil {
					loaded.window = loadedContext(find(listed, model))
				}
			}
			return loaded, "", nil
		case <-tick.C:
			spent(time.Since(started))
		}
	}
}

// unload unloads the given instance ID from LM Studio.
func (s *server) unload(ctx context.Context, id string) error {
	_, _, err := s.call(ctx, http.MethodPost, "/api/v1/models/unload", map[string]any{"instance_id": id}, unloadWait)
	return err
}

// answered represents an HTTP error returned by LM Studio.
type answered struct {
	status int
	words  string
}

func (a *answered) Error() string {
	if a.words != "" {
		return a.words
	}
	return fmt.Sprintf("LM Studio returned HTTP %d", a.status)
}

// said extracts LM Studio's error message from err if present.
func said(err error) string {
	if failure, ok := errors.AsType[*answered](err); ok {
		return failure.words
	}
	return ""
}

// call sends an HTTP request to LM Studio's API and returns the decoded JSON response.
func (s *server) call(ctx context.Context, method, path string, body any, limit time.Duration) (map[string]any, int, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, s.root+path, reader)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	s.form.Set(request.Header, s.key)
	response, err := httpx.Client(s.env, limit).Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, answerLimit))
	if err != nil {
		return nil, response.StatusCode, err
	}
	var decoded any
	_ = json.Unmarshal(data, &decoded)
	answer, _ := decoded.(map[string]any)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return answer, response.StatusCode, &answered{status: response.StatusCode, words: httpx.Message(decoded)}
	}
	if answer == nil {
		answer = map[string]any{}
	}
	return answer, response.StatusCode, nil
}

// find returns the model entry matching model by key or id.
func find(listed []any, model string) map[string]any {
	for _, raw := range listed {
		entry, _ := raw.(map[string]any)
		if entry != nil && (cast.ToString(entry["key"]) == model || cast.ToString(entry["id"]) == model) {
			return entry
		}
	}
	return nil
}

// loadedContext returns the context_length of the first loaded instance, or 0 if unset.
func loadedContext(entry map[string]any) int {
	instances, _ := entry["loaded_instances"].([]any)
	for _, raw := range instances {
		loaded, _ := raw.(map[string]any)
		settings, _ := loaded["config"].(map[string]any)
		if n := cast.ToInt(settings["context_length"]); n > 0 {
			return n
		}
	}
	return 0
}

// other identifies a loaded instance of a different model.
type other struct {
	model, id string
}

// othersLoaded returns all loaded instances for models other than model.
func othersLoaded(listed []any, model string) []other {
	var out []other
	for _, raw := range listed {
		entry, _ := raw.(map[string]any)
		name := cmp.Or(cast.ToString(entry["key"]), cast.ToString(entry["id"]))
		if entry == nil || name == model {
			continue
		}
		instances, _ := entry["loaded_instances"].([]any)
		for _, loaded := range instances {
			held, _ := loaded.(map[string]any)
			if id := cast.ToString(held["id"]); id != "" {
				out = append(out, other{model: name, id: id})
			}
		}
	}
	return out
}

// Holding returns currently loaded models and their context lengths for status and doctor checks.
func Holding(ctx context.Context, cfg *config.Config, route provider.Route) (map[string]int, error) {
	s := &server{root: lmstudiomodels.Root(route.BaseURL), shown: lmstudiomodels.Root(route.Shown()), key: route.APIKey, form: route.ModelsKeyForm(),
		env: cfg.Getenv}
	listed, _, err := s.list(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	for _, raw := range listed {
		entry, _ := raw.(map[string]any)
		if n := loadedContext(entry); n > 0 || len(cast.ToSlice(entry["loaded_instances"])) > 0 {
			out[cmp.Or(cast.ToString(entry["key"]), cast.ToString(entry["id"]))] = n
		}
	}
	return out, nil
}

// Most returns the maximum supported context length for model, or 0 if unavailable.
func Most(ctx context.Context, cfg *config.Config, route provider.Route, model string) (int, bool, error) {
	s := &server{root: lmstudiomodels.Root(route.BaseURL), shown: lmstudiomodels.Root(route.Shown()), key: route.APIKey, form: route.ModelsKeyForm(),
		env: cfg.Getenv}
	listed, _, err := s.list(ctx)
	if err != nil {
		return 0, false, err
	}
	entry := find(listed, model)
	if entry == nil {
		return 0, false, nil
	}
	return cast.ToInt(entry["max_context_length"]), true, nil
}
