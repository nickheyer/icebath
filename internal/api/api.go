// Package api serves the HTTP API for external clients, including OpenAI-compatible endpoints, sessions, runs, and plugin routes.
// Routes are mounted per profile with API key authentication.
package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/document"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Source identifies sessions and runs created through the HTTP API.
const Source = "api_server"

// Route defines an HTTP endpoint served by the API.
type Route struct {
	// Name is the route identifier reported in capabilities, such as run_status.
	Name         string
	Method, Path string
	// Handle processes requests for the resolved profile config.
	Handle Handler
	// Open allows unauthenticated access without a profile API key.
	Open bool
}

// Handler processes an API request for the resolved profile config and returns an error formatted for OpenAI-compatible clients.
type Handler func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error

// Registrant is a feature that adds HTTP routes to the API.
type Registrant interface {
	// Routes returns additional HTTP routes exposed by the registrant, or nil if it only provides capabilities.
	Routes() []Route
}

// Advertiser is a registrant that serves an endpoint of its own on the server's listener, beside the API's routes, and describes it
// in /v1/capabilities.
type Advertiser interface {
	// Advertised describes, for cfg's profile, each endpoint the registrant serves by name: its method, its path and what it speaks.
	Advertised(cfg *config.Config) map[string]map[string]any
}

// Agent handles interactive approvals, clarification questions, steering, and per-session model overrides.
type Agent interface {
	// Approve resolves a pending approval prompt with one of its valid choices.
	Approve(ctx context.Context, session, id, choice string) error
	// Answer submits responses to a pending question set.
	Answer(ctx context.Context, session, set, question string, values []string) error
	// Steer injects user guidance into an active turn.
	Steer(ctx context.Context, session, text string) error
	// Main returns the profile's default provider and model as configured, preserving ${VAR} references for display.
	Main(cfg *config.Config) (provider, model string)
	// Hold locks the session to a specific provider, model, effort, and speed, or clears overrides when to is zero.
	Hold(ctx context.Context, session string, to Hold) error
	// Held returns the session's active model override, or the zero value if using the profile default.
	Held(session *sessionsv1.Session) Hold
}

// Hold specifies per-session overrides for provider, model, reasoning effort, and service tier.
type Hold struct {
	Provider, Model, Effort, Speed string
}

// Providers lists configured providers and their available models.
type Providers interface {
	List(ctx context.Context, request *providerv1.ListRequest) (*providerv1.ListResponse, error)
	Models(ctx context.Context, request *providerv1.ModelsRequest) (*providerv1.ModelsResponse, error)
}

// Apps exposes gateway chat platforms and webhook connections to the API.
type Apps interface {
	Platforms(cfg *config.Config) []gateway.Platform
	Connection(profile, name string) (gateway.Connection, error)
	Statuses(profile string) []gateway.Status
}

type Registry struct {
	registrants []Registrant
	// Parent API host, or nil on the root registry.
	host *API
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Routes returns all registrant routes in registration order.
func (r *Registry) Routes() []Route {
	var routes []Route
	for _, registrant := range r.registrants {
		routes = append(routes, registrant.Routes()...)
	}
	return routes
}

// Host returns the parent API host.
func (r *Registry) Host() *API {
	return r.host
}

// all returns all registrants, flattening nested registries in place.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// capability finds the first registrant implementing T, searching nested registries.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// API serves HTTP API endpoints across all configured profiles.
type API struct {
	Registry
	config    *config.Config
	runner    *runner.Runner
	sessions  *sessions.Registry
	providers *provider.Registry
	// Provider catalog service, set via Listing.
	listing Providers
	// Translates sandbox file paths to host paths when non-nil.
	terminal *terminal.Terminal
	// Optional registries for tools, skills, and gateway chat platforms.
	tools   *tools.Tools
	skills  *skills.Registry
	apps    Apps
	started time.Time

	// Protects per-profile API state files under state.json.
	state sync.Mutex
	mu    sync.Mutex
	// Admitted turns per profile, active request/stream handlers, detached background runs, and the last time any finished.
	answering map[string]int
	attached  int
	detached  int
	lastDone  time.Time
	// In-flight idempotency keys, closed when the response is persisted.
	flights map[string]chan struct{}
	// Tracked async runs keyed by run ID.
	live map[string]*tracked
	// Daily request counters and latencies per profile.
	meters map[string]*meter
	// Profile and provider pairs whose account usage is being refreshed in the background.
	usaging map[string]bool
	// Delegated child sessions that followed runs reach, keyed by child session ID, so nested subagents reach the run's stream.
	kids map[string]kid
	// Identifies this API instance on idempotency reservations, so a reservation another process left behind is told apart. Mount
	// makes it, before any route that reserves a key is served.
	instance string
	// Makes instance once, however many listeners mount the routes.
	named sync.Once
	// Lazily initialized document text extractor.
	documents *document.Reader
}

func New(cfg *config.Config, host *runner.Runner, stores *sessions.Registry, providers *provider.Registry, sandboxes *terminal.Terminal,
	toolset *tools.Tools, skillset *skills.Registry, apps *gateway.Gateway) *API {
	apiconfig.Register(cfg)
	a := &API{config: cfg, runner: host, sessions: stores, providers: providers, terminal: sandboxes, tools: toolset, skills: skillset,
		started: time.Now(), answering: map[string]int{}, flights: map[string]chan struct{}{}, live: map[string]*tracked{},
		meters: map[string]*meter{}, usaging: map[string]bool{}, kids: map[string]kid{}}
	// Avoid storing a typed nil interface when apps is nil.
	if apps != nil {
		a.apps = apps
	}
	a.Registry.host = a
	return a
}

// Register adds a registrant and links nested registries to this host.
func (a *API) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// Listing sets the provider catalog used for /v1/models and /api/model/options.
func (a *API) Listing(providers Providers) {
	a.listing = providers
}

// Sources registers the API run source, whose runs finish on their own for a while when icebath stops, because a caller waits for them.
func (a *API) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "API", Finishes: true}}
}

// attend counts an active API request, stream, or bot delivery wait so the server stays awake while it runs.
func (a *API) attend() func() {
	a.mu.Lock()
	a.attached++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.attached--
		a.lastDone = time.Now()
		a.mu.Unlock()
	}
}

// servingKey carries the API that answers a request, so Attend counts a waiting client in that API.
type servingKey struct{}

// Attend counts a client that a registrant's route keeps waiting, on a stream or for a reply, as attached until the function it returns
// is called, as the API counts its own streams and turns. The server then neither ends nor suspends itself for idleness while the client
// waits (Attached). Outside the API's routes it counts nothing.
func Attend(r *http.Request) (release func()) {
	if a, ok := r.Context().Value(servingKey{}).(*API); ok {
		return a.attend()
	}
	return func() {}
}

// Attached counts active API requests, open streams, delivery waits, and detached runs, and reports the last time any were active.
func (a *API) Attached() (int, time.Time) {
	a.mu.Lock()
	active := a.attached + a.detached
	last := a.lastDone
	a.mu.Unlock()
	if active > 0 {
		return active, time.Now()
	}
	return 0, last
}

// Served counts the routes Mount serves under each prefix: the built-in routes and the registrants' routes, deduplicated by method and
// path.
func (a *API) Served() int {
	return len(a.routes())
}

// routes returns built-in and registrant routes deduplicated by method and path, keeping the first match.
func (a *API) routes() []Route {
	var out []Route
	taken := map[string]bool{}
	own := slices.Concat(a.basics(), a.chats(), a.responses(), a.runs(), a.sessionRoutes(), a.offers(), a.posts())
	for _, served := range append(own, a.Routes()...) {
		if pattern := served.Method + " " + served.Path; !taken[pattern] {
			taken[pattern] = true
			out = append(out, served)
		}
	}
	return out
}

// URL prefixes handled by the API for CORS preflight and JSON 404/405 responses. Three disjoint patterns claim the paths under /p/: /p/
// itself, /p/{profile}, and everything below /p/{profile}/. A preflight or an unknown path under a profile then answers with that
// profile's api.cors_origins, like that profile's own routes. A single pattern over all of /p/ has no profile wildcard, and an OPTIONS
// pattern over all of /p/ would conflict with the methodless patterns below it.
var places = []string{"/v1/", "/api/", "/p/{$}", "/p/{profile}", "/p/{profile}/", "/health", "/health/"}

// Methods the JSON 405 answer offers in Allow, in the order it lists them: every method the API's routes use.
var probed = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// Mount registers all API routes under the default and /p/{profile} prefixes, applying keyed auth to non-open routes.
func (a *API) Mount(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	// Only the routes mounted here reserve idempotency keys, so the instance name is made when the first listener mounts them.
	a.named.Do(func() { a.instance = strs.Random(16) })
	for _, served := range a.routes() {
		for _, prefix := range []string{"", "/p/{profile}"} {
			var answer http.Handler = a.answer(served.Handle)
			if !served.Open {
				answer = keyed(answer)
			}
			mux.Handle(served.Method+" "+prefix+served.Path, a.guard(answer))
		}
	}
	// Handle CORS preflight requests without authentication.
	asked := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	// Return structured JSON 404/405 responses for unmatched API paths instead of falling through to auth or plain-text handlers.
	missed := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allowed []string
		for _, method := range probed {
			probe := r.Clone(r.Context())
			probe.Method = method
			if _, pattern := mux.Handler(probe); strings.HasPrefix(pattern, method+" ") {
				allowed = append(allowed, method)
			}
		}
		if len(allowed) > 0 {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			fail(w, &failure{Status: http.StatusMethodNotAllowed, Kind: invalidRequest, Code: "method_not_allowed",
				Message: fmt.Sprintf("%s requires %s, not %s.", r.URL.Path, strs.Or(allowed), r.Method)})
			return
		}
		fail(w, missing("route_not_found", "No route matches %s. Check /v1/capabilities for available endpoints.", r.URL.Path))
	}))
	for _, under := range places {
		mux.Handle("OPTIONS "+under, asked)
		mux.Handle(under, missed)
	}
}

// profile resolves the target profile config from request context, path parameter, or server default.
func (a *API) profile(r *http.Request) (*config.Config, error) {
	if cfg := server.Routed(r.Context()); cfg != nil {
		return cfg, nil
	}
	if name := r.PathValue("profile"); name != "" {
		found, err := a.config.Of(name)
		if err != nil {
			return nil, missing("profile_not_found", "Profile %s does not exist.", name)
		}
		return found, nil
	}
	return a.config, nil
}

// guard sets security and CORS headers on every API response.
func (a *API) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, header := range guarded {
			w.Header().Set(header[0], header[1])
		}
		if cfg, err := a.profile(r); err == nil {
			cors(w, r, cfg)
		}
		next.ServeHTTP(w, r)
	})
}

// answer resolves the request profile, checks whether the API is enabled, and formats returned errors.
func (a *API) answer(handle Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg, err := a.profile(r)
		if err == nil && !cfg.GetBool(apiconfig.Enabled) {
			err = &failure{Status: http.StatusNotFound, Kind: notFound, Code: "api_disabled", Message: "Profile " + cfg.Profile() +
				" has the HTTP API disabled. Enable it in /settings api."}
		}
		if err == nil {
			// The handler's request carries the API, so a registrant's route that keeps its client waiting counts it (Attend, Feed).
			err = handle(w, r.WithContext(context.WithValue(r.Context(), servingKey{}, a)), cfg)
		}
		if err != nil {
			fail(w, err)
		}
	})
}
