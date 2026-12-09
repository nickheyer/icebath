// Models of LM Studio loaded before the requests of a session go out, so a turn neither fails nor stalls on a model LM Studio does not hold
// in memory, and those icebath loaded let go of once nothing asks them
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

	"github.com/nickheyer/icebath/v2/internal/config"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	lmstudiomodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// How long a model found loaded is taken as loaded, so the requests of that time ask LM Studio nothing
	known = 30 * time.Second
	// Longest the listing of LM Studio's models is waited for, alpha's
	listWait = 10 * time.Second
	// Longest an unload is waited for
	unloadWait = 30 * time.Second
	// How often a load that is waited for says how long it has taken
	tell = 2 * time.Second
	// Most bytes of an answer of LM Studio read
	answerLimit = 16 << 20
)

// What came of a load, as Monitoring counts it
const (
	Loaded   = "loaded"
	Room     = "room"
	Failed   = "failed"
	Clamped  = "clamped"
	Idle     = "idle"
	Released = "released"
)

// Loads the models of LM Studio the sessions of this process use, one load of a model at a time, and unloads those it loaded once nothing
// asked them for Unload after
type Loader struct {
	providers *provider.Registry
	mu        sync.Mutex
	// Until when each model is taken as loaded, by server and model
	loaded map[string]time.Time
	// One load of a model at a time, by server and model
	loading map[string]*sync.Mutex
	// Instances this process loaded, by server and model
	held map[string]*instance
	// Loads and unloads so far, by what came of them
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

// A model icebath had LM Studio load
type instance struct {
	server *server
	// Key of the model and the id of the instance LM Studio gave it
	model, id string
	// Tokens it was loaded to take in at once, 0 when LM Studio did not say
	window int
	// When it was loaded, and last asked for
	loadedAt, usedAt time.Time
	// Unload after as it was last read, and the timer that unloads it once that passed with no request
	idle  time.Duration
	timer *time.Timer
}

// What a user is told of a model icebath loaded
type Held struct {
	Server, Model string
	Context       int
	Loaded, Used  time.Time
	// Unloaded after this long with no request, never for 0
	Idle time.Duration
}

// The models this process loaded and holds, by server then model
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

// Loads and unloads of this process, each by what came of it
func (l *Loader) Tallies() (map[string]int, map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return maps.Clone(l.loads), maps.Clone(l.unloads)
}

// The Prepare of LM Studio's kind: before a request goes out, unless Load models says LM Studio loads it on the first request, the model
// of the request is found in LM Studio's listing and loaded there when no instance of it is, the wait said in lines a user sees. A model
// found loaded is taken as loaded for a while. LM Studio not answering, a model it does not have and a load it refused are refusals in
// words. The route as it is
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

// The model loaded in LM Studio: found loaded, otherwise loaded with the options of the settings, other models unloaded to make room where
// the load failed beside them and Make room says so
func (l *Loader) ensure(ctx context.Context, view config.View, s *server, model, key string, wait func(string)) error {
	listed, status, err := s.list(ctx)
	switch {
	case status == http.StatusNotFound:
		// An LM Studio older than its own API of models loads the model itself as the request arrives
		log.Debug().Str("server", s.shown).Msg("LM Studio has no API of its models, so it loads the model of a request itself")
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return refusal(model, fmt.Sprintf("LM Studio at %s refused the key icebath sent. Set the key of the LM Studio provider in /providers to the "+
			"one LM Studio's server asks for.", s.shown), provider.ErrAuth)
	case err != nil:
		return refusal(model, fmt.Sprintf("LM Studio does not answer at %s: %s. Start its server in LM Studio (Developer, then Start server), or "+
			"correct the address of the LM Studio provider in /providers.", s.shown, httpx.Unaddressed(err)), provider.ErrNetwork)
	}
	entry := find(listed, model)
	if entry == nil {
		return refusal(model, fmt.Sprintf("LM Studio has no model %s. Download it in LM Studio, or pick one it has with /model.", model),
			provider.ErrModelNotFound)
	}
	// An instance of it loaded is taken as it runs, and an LM Studio that lists no instances says nothing to load by, as alpha reads it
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
					log.Warn().Str("model", other.model).Err(failed).Msg("LM Studio did not unload a model to make room")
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
			return refusal(model, fmt.Sprintf("LM Studio could not load %s: %s It holds %s now. Unload them in LM Studio, or enable "+
				"\"Unload other models\" on the LM Studio provider in /providers.", model, strs.Sentence(words), strs.And(names)), provider.ErrServer)
		}
	}
	if err != nil {
		l.count(Failed)
		if words == "" {
			words = httpx.Unaddressed(err).Error()
		}
		return refusal(model, fmt.Sprintf("LM Studio could not load %s: %s Look at the model in LM Studio, or pick another with /model.", model,
			strs.Sentence(words)), provider.ErrServer)
	}
	l.count(Loaded)
	l.know(key)
	l.hold(view, key, s, model, loaded)
	log.Info().Str("model", model).Int("context", loaded.window).Msg("LM Studio loaded the model a session uses")
	return nil
}

// Options of a load as the settings give them: the context clamped to the most the model takes, said when it is, and the runtime options
// that are not left to LM Studio
func (l *Loader) options(view config.View, entry map[string]any, model string, wait func(string)) map[string]any {
	out := map[string]any{"model": model, "echo_load_config": true}
	if asked := view.GetInt(lmstudioconfig.Context); asked > 0 {
		if most := cast.ToInt(entry["max_context_length"]); most > 0 && asked > most {
			wait(fmt.Sprintf("%s takes at most %s tokens, so it is loaded with %s rather than the %s of Context size.", model, strs.Thousands(most),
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

// A request whose model could not be readied, refused in icebath's own words, which moves the session to its fallback model
func refusal(model, text string, kind provider.ErrorKind) error {
	no, yes := false, true
	return &provider.APIError{Provider: lmstudioconfig.Title, Model: model, Kind: kind, Message: text, Own: true, Retry: &no, Fallback: &yes}
}

// Whether the model is taken as loaded now
func (l *Loader) fresh(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Now().Before(l.loaded[key])
}

// Takes the model as loaded for a while
func (l *Loader) know(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loaded[key] = time.Now().Add(known)
}

// The lock of the loads of the model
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

// Keeps the instance icebath loaded, unloaded once Unload after passed with no request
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

// A request for the model: its instance, when icebath loaded it, is used now, and Unload after is read again
func (l *Loader) touch(view config.View, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := l.held[key]; i != nil {
		i.usedAt = time.Now()
		l.arm(key, i, view.GetDuration(lmstudioconfig.UnloadAfter))
	}
}

// Sets the timer that unloads the instance once it went unasked for idle, none for 0; l.mu held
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

// Unloads the instance that went unasked for its whole Unload after, or waits the rest of it where it was asked meanwhile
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
		log.Warn().Str("model", i.model).Err(err).Msg("LM Studio did not unload a model icebath loaded and nothing asked for a while")
	}
	l.released(key, Idle)
}

// Forgets the instance of the model, unloaded for the reason given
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

// Unloads every instance this process loaded and still holds, as icebath stops: what it loaded for a session does not outlive it in LM
// Studio's memory when Unload after asks models to go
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

// LM Studio's server as one request reaches it: its root, the root as the settings write it, its key and the environment of the profile
type server struct {
	root, shown, key string
	// Header the key goes in, as the provider's Key header setting names it
	form provider.KeyHeader
	env  httpx.Env
}

// Every model LM Studio lists, with the status it answered. An error when it gave no list
func (s *server) list(ctx context.Context) ([]any, int, error) {
	answer, status, err := s.call(ctx, http.MethodGet, "/api/v1/models", nil, listWait)
	if err != nil {
		return nil, status, err
	}
	listed, ok := answer["models"].([]any)
	if !ok {
		return nil, status, errors.New("its list of models is not one icebath can read")
	}
	return listed, status, nil
}

// Loads the model with the options, telling how long it has taken every while: the instance as LM Studio answered it. On failure, LM
// Studio's own words when it gave any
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
				// The answer gave no window: the listing says what the instance runs with, as alpha reads it after a load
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

// Unloads the instance of the id
func (s *server) unload(ctx context.Context, id string) error {
	_, _, err := s.call(ctx, http.MethodPost, "/api/v1/models/unload", map[string]any{"instance_id": id}, unloadWait)
	return err
}

// Failure of a call LM Studio answered, with its own words
type answered struct {
	status int
	words  string
}

func (a *answered) Error() string {
	if a.words != "" {
		return a.words
	}
	return fmt.Sprintf("LM Studio answered with HTTP status %d", a.status)
}

// LM Studio's own words of a failure, empty when it gave none
func said(err error) string {
	if failure, ok := errors.AsType[*answered](err); ok {
		return failure.words
	}
	return ""
}

// One call of LM Studio's own API, its JSON answer decoded, through the proxy and authorities of the profile's environment and the dial of
// every connection of icebath. The status it answered with, 0 when none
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
	request.Header.Set("User-Agent", provider.UserAgent("icebath-cli"))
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

// The entry of the listing whose key or id is the model, nil for none
func find(listed []any, model string) map[string]any {
	for _, raw := range listed {
		entry, _ := raw.(map[string]any)
		if entry != nil && (cast.ToString(entry["key"]) == model || cast.ToString(entry["id"]) == model) {
			return entry
		}
	}
	return nil
}

// Window the first loaded instance of the entry runs with, 0 when none is loaded or none says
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

// An instance of another model LM Studio holds
type other struct {
	model, id string
}

// Instances LM Studio holds of every model but the one given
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

// What LM Studio holds now: each model loaded with the window it runs with, by server and model. For the doctor and the report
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

// The most tokens LM Studio takes for the model, 0 when it does not say or does not list it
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
