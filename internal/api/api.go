// Package api serves the HTTP API other programs reach the agent through: the requests an OpenAI client makes, answered by the agent
// with its tools, the sessions and the runs of each profile, and the routes plugins bring, such as those of the scheduled jobs. Its routes
// are served by icebath server beside the services, each profile under a key of its own
package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Surface of the runs and the sessions the API starts
const Source = "api_server"

// One thing the API serves, by how it is asked for and where
type Route struct {
	// What it is called in what the API tells of itself, such as run_status
	Name         string
	Method, Path string
	// Answers a request for the profile the request names
	Handle Handler
	// It answers anyone, with or without the key
	Open bool
}

// What answers one request, for the profile the request names. What it returns it failed for, which is answered in the shape an OpenAI
// client reads
type Handler func(w http.ResponseWriter, r *http.Request, cfg *config.Config) error

type Registrant interface {
	// Routes the registrant serves beside those of the API, none for one that only brings an ability, such as the agent
	Routes() []Route
}

// What answers the prompts of a run that goes on and takes guidance for it, the agent. The registrant that runs sessions says so by
// having this too
type Agent interface {
	// Answers the approval prompt of the id with one of the choices it takes, deny among them
	Approve(ctx context.Context, session, id, choice string) error
	// Answers one question of the set the agent asked: the choices picked or the text typed
	Answer(ctx context.Context, session, set, question string, values []string) error
	// Has the reply being written take the guidance into account
	Steer(ctx context.Context, session, text string) error
	// The provider and the model the agent of the profile answers with while nothing names another, as the settings write them, every
	// ${NAME} kept: what a program is told of them
	Main(cfg *config.Config) (provider, model string)
	// Holds the session to the model of the provider for every later answer in it, thinking as hard and answering as fast as the hold
	// says where it says so. With neither a provider nor a model it lets go of all of it, so the model of the profile answers in the
	// session again
	Hold(ctx context.Context, session string, to Hold) error
	// What the session is held to, nothing for one that takes the model of the profile as the profile has it
	Held(session *sessionsv1.Session) Hold
}

// What a session is held to for every answer in it: the model of a provider, how hard it thinks and how fast it answers. Empty for
// what the session takes from the profile
type Hold struct {
	Provider, Model, Effort, Speed string
}

// What lists the providers of a profile and the models each offers, as the model picker of the app reads them: the service of the
// providers, which Listing names
type Providers interface {
	List(ctx context.Context, request *providerv1.ListRequest) (*providerv1.ListResponse, error)
	Models(ctx context.Context, request *providerv1.ModelsRequest) (*providerv1.ModelsResponse, error)
}

// The chat apps of the profiles, as far as the API tells how they stand and hands them what they are posted: the host of the chat apps
type Apps interface {
	Platforms(cfg *config.Config) []gateway.Platform
	Connection(profile, name string) (gateway.Connection, error)
	Statuses(profile string) []gateway.Status
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *API
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Every route the registrants serve, in the order they were registered
func (r *Registry) Routes() []Route {
	var routes []Route
	for _, registrant := range r.registrants {
		routes = append(routes, registrant.Routes()...)
	}
	return routes
}

// Host the registry is nested in, through which plugins reach what the API keeps
func (r *Registry) Host() *API {
	return r.host
}

// Every registrant, those of nested registries in their place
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

// First registrant with the capability, looked for in nested registries too
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.all() {
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// The HTTP API of the profiles of this icebath
type API struct {
	Registry
	config    *config.Config
	runner    *runner.Runner
	sessions  *sessions.Registry
	providers *provider.Registry
	// What lists the providers of a profile and the models each offers, nil until Listing names it
	listing Providers
	// Where the commands of each profile run, which says how a sandbox sees the files kept for it. nil where every path is as it is
	terminal *terminal.Terminal
	// The tools and the skills of the profiles, which the API lists, and the chat apps, which it tells the state of and hands what
	// they are posted. Each nil where there is none
	tools   *tools.Tools
	skills  *skills.Registry
	apps    Apps
	started time.Time

	// Held while what the API keeps of a profile is read or changed
	state sync.Mutex
	mu    sync.Mutex
	// Requests the agent answers now, by profile
	answering map[string]int
	// Requests under an idempotency key that are being answered, each closed once its answer is kept
	flights map[string]chan struct{}
	// Runs of the API this icebath follows, by the ids programs know them by
	live map[string]*tracked
	// What reads the documents programs send, made when the first one arrives
	documents *document.Reader
}

func New(cfg *config.Config, host *runner.Runner, stores *sessions.Registry, providers *provider.Registry, sandboxes *terminal.Terminal,
	toolset *tools.Tools, skillset *skills.Registry, apps *gateway.Gateway) *API {
	apiconfig.Register(cfg)
	a := &API{config: cfg, runner: host, sessions: stores, providers: providers, terminal: sandboxes, tools: toolset, skills: skillset,
		started: time.Now(), answering: map[string]int{}, flights: map[string]chan struct{}{}, live: map[string]*tracked{}}
	// A nil host of the chat apps is no chat apps at all, which an interface holding a nil pointer would not say
	if apps != nil {
		a.apps = apps
	}
	a.Registry.host = a
	return a
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (a *API) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// Has the API tell programs of the providers of a profile and the models each offers what the listing tells, such as the service of the
// providers tells the app
func (a *API) Listing(providers Providers) {
	a.listing = providers
}

// The API is a source of runs: every request the agent answers is one
func (a *API) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "API"}}
}

// Everything the API serves: its own routes, then those the registrants bring, one whose method and path a route before it took left out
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

// Places of the server the API answers under: each path below one that ends in a slash, and the one that does not
var places = []string{"/v1/", "/api/", "/p/", "/health", "/health/"}

// Mounts the routes of the API on the mux: each as it is for the profile the server runs on, and under /p/<profile> for any other.
// Keyed wraps a handler so that it answers only a request that carries the key of its profile
func (a *API) Mount(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, served := range a.routes() {
		for _, prefix := range []string{"", "/p/{profile}"} {
			var answer http.Handler = a.answer(served.Handle)
			if !served.Open {
				answer = keyed(answer)
			}
			mux.Handle(served.Method+" "+prefix+served.Path, a.guard(answer))
		}
	}
	// A browser asks first whether a page may call, which is answered without the key
	asked := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	// Anything else under the places of the API is none of its routes, which a program is told in the shape it reads rather than asked
	// for the password of the server. A path served for other methods names them
	missed := a.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allowed []string
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete} {
			probe := r.Clone(r.Context())
			probe.Method = method
			if _, pattern := mux.Handler(probe); strings.HasPrefix(pattern, method+" ") {
				allowed = append(allowed, method)
			}
		}
		if len(allowed) > 0 {
			w.Header().Set("Allow", strings.Join(allowed, ", "))
			fail(w, &failure{Status: http.StatusMethodNotAllowed, Kind: invalidRequest, Code: "method_not_allowed",
				Message: fmt.Sprintf("%s is asked for with %s, not with %s.", r.URL.Path, strs.Or(allowed), r.Method)})
			return
		}
		fail(w, missing("route_not_found", "The API serves nothing at %s. /v1/capabilities lists what it serves.", r.URL.Path))
	}))
	for _, under := range places {
		mux.Handle("OPTIONS "+under, asked)
		mux.Handle(under, missed)
	}
}

// Settings of the profile a request is for: the one whose key it carried, otherwise the one its path names, otherwise the one the server
// runs on
func (a *API) profile(r *http.Request) (*config.Config, error) {
	if cfg := server.Routed(r.Context()); cfg != nil {
		return cfg, nil
	}
	if name := r.PathValue("profile"); name != "" {
		found, err := a.config.Of(name)
		if err != nil {
			return nil, missing("profile_not_found", "There is no profile named %s.", name)
		}
		return found, nil
	}
	return a.config, nil
}

// Sets what every answer carries, and what lets the page of an allowed website read it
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

// Runs a handler for the profile of its request, and answers with what it failed for. A profile that answers no programs is not there
func (a *API) answer(handle Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg, err := a.profile(r)
		if err == nil && !cfg.GetBool(apiconfig.Enabled) {
			err = &failure{Status: http.StatusNotFound, Kind: notFound, Code: "api_disabled", Message: "The profile " + cfg.Profile() +
				" does not accept API requests. Turn on Answer programs in /settings api."}
		}
		if err == nil {
			err = handle(w, r, cfg)
		}
		if err != nil {
			fail(w, err)
		}
	})
}
