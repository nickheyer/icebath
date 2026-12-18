package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/remote"
	"github.com/nickheyer/icebath/v2/internal/launch"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type Registrant interface {
	Mount(services *connect.Server)
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Mount(services *connect.Server) {
	for _, registrant := range r.registrants {
		registrant.Mount(services)
	}
}

func (r *Registry) Close() error {
	var errs []error
	for _, registrant := range slices.Backward(r.registrants) {
		if closer, ok := registrant.(io.Closer); ok {
			errs = append(errs, closer.Close())
		}
	}
	return errors.Join(errs...)
}

// Router is a registrant that exposes plain HTTP routes alongside Connect services.
type Router interface {
	// Routes registers HTTP routes on mux. keyed wraps handlers that require the target profile's API key (available via Routed).
	Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler)
}

// Routes registers plain HTTP routes for all Router registrants.
func (r *Registry) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, registrant := range r.registrants {
		if router, ok := registrant.(Router); ok {
			router.Routes(mux, keyed)
		}
	}
}

type Server struct {
	Registry
	// Connected windows and per-profile notice queues.
	Windows *Windows
	Notices *Notices
	config  *config.Config
	// Connect service server initialized lazily after all registrants are added.
	services     *connect.Server
	servicesOnce sync.Once
	// Profile names with verified or initialized HTTP API keys in this process.
	keys sync.Map
	// Listening address and start timestamp. Empty when not serving.
	mu    sync.Mutex
	at    string
	since time.Time
	// Container account switched to at startup, or zero if no switch occurred.
	became Account
	// OS resource limits applied at startup.
	limits Limits
	// Language resolvers for window requests and HTTP API requests. Defaults to English when nil.
	speak  func(profile, named string) *lang.Language
	accept func(cfg *config.Config, accept string) *lang.Language
	// Instance ID and lifecycle state reported on the local control channel.
	control controlState
	// Single-use tickets for local clients, set while serving.
	tickets atomic.Pointer[Tickets]
	// Extends systemd's start deadline from Boot until the server reports ready.
	boot booting
	// The stretch of this process hosting its settings folder for other terminals, nil while it hosts nothing.
	tenure atomic.Pointer[Tenure]
	// The publication of this window's in-process server to the other terminals of its settings folder, nil unless a window hosts.
	hosted atomic.Pointer[Hosted]
	// The window publication whose terminals share this window's sessions: the one hosted holds, or one a server took over that still
	// serves the terminals attached to it. Nil when no window shares its sessions.
	sharing atomic.Pointer[Hosted]
	// Optional callback identifying agent-spawned processes running outside this process tree.
	spawned atomic.Pointer[func(pid int) bool]
	// Pending /confirm requests from unproven local callers.
	confirms confirms
}

// Close stops extending systemd's start deadline, waits for the request under way and closes every registrant in reverse order.
func (s *Server) Close() error {
	s.boot.end()
	return s.Registry.Close()
}

// Config returns the configuration the server serves.
func (s *Server) Config() *config.Config {
	return s.config
}

// Serving returns the server's listening address and start time, or zero values when not serving.
func (s *Server) Serving() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at, s.since
}

type routedKey struct{}

// keyIDKey stores the authenticated HTTP API key identifier in the request context.
type keyIDKey struct{}

// KeyID returns an opaque client identifier derived from the authenticated profile and API key, or empty if keyed middleware did not run.
func KeyID(ctx context.Context) string {
	id, _ := ctx.Value(keyIDKey{}).(string)
	return id
}

// keyID hashes profile and key with SHA-256 and returns the first 16 bytes in hex.
func keyID(profile, key string) string {
	sum := sha256.Sum256([]byte(profile + "\x00" + key))
	return hex.EncodeToString(sum[:16])
}

// Routed returns the target profile config attached by keyed middleware, or nil if keyed did not run.
func Routed(ctx context.Context) *config.Config {
	cfg, _ := ctx.Value(routedKey{}).(*config.Config)
	return cfg
}

// keep initializes and validates the HTTP API key for cfg once per run, saving a generated key to .env unless already set in the environment.
func (s *Server) keep(cfg *config.Config) {
	// A profile a plugin runs elsewhere has its .env written by that backend, never by this host.
	if cfg.Away() != nil {
		return
	}
	if _, done := s.keys.LoadOrStore(cfg.Profile(), true); done {
		return
	}
	given, started := os.LookupEnv(serverconfig.APIKeyVariable)
	written, kept := cfg.Dotenv()[serverconfig.APIKeyVariable]
	switch {
	case !started || given == "" || !kept:
		// No conflict when the startup environment key or .env key is absent.
	case written == "":
		// Remove an empty .env entry (for example from a template) so it does not shadow the startup key.
		if _, err := cfg.RemoveEnv(serverconfig.APIKeyVariable); err != nil {
			log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("Empty " + serverconfig.APIKeyVariable + " entry in profile .env " +
				"shadows the startup key and could not be removed")
		} else {
			log.Info().Str("profile", cfg.Profile()).Msg("Removed empty " + serverconfig.APIKeyVariable + " entry in profile .env that " +
				"shadowed the startup key")
		}
	case written != given:
		log.Warn().Str("profile", cfg.Profile()).Msg(serverconfig.APIKeyVariable + " is set in both the startup environment and profile " +
			".env, and the .env value takes precedence")
	}
	if key := cfg.Getenv(serverconfig.APIKeyVariable); key != "" {
		if len(key) < serverconfig.APIKeyLength {
			log.Warn().Str("profile", cfg.Profile()).Msgf("HTTP API key is shorter than %d characters, so API requests are rejected "+
				"until %s is updated", serverconfig.APIKeyLength, serverconfig.APIKeyVariable)
		}
		return
	}
	if err := cfg.SaveEnv(serverconfig.APIKeyVariable, strs.Random(32)); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).
			Msg("Failed to save generated HTTP API key, so API requests are rejected until " + serverconfig.APIKeyVariable + " is set")
	}
}

// refuse writes an OpenAI-compatible JSON error response.
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="icebath"`)
	}
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error", "param": nil, "code": code}})
	w.Write(body)
}

// keyed enforces Bearer token authentication against the profile's API key (from the path or default profile).
func (s *Server) keyed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.config
		if name := r.PathValue("profile"); name != "" {
			found, err := s.config.Of(name)
			if err != nil {
				refuse(w, http.StatusNotFound, "profile_not_found", "Profile "+name+" not found.")
				return
			}
			cfg = found
		}
		if away := cfg.Away(); away != nil {
			refuse(w, http.StatusConflict, "profile_runs_elsewhere", away.Error())
			return
		}
		if grant, ok := Granted(r.Context()); ok && grant.Can("http:owner") && grant.Reaches(cfg.Profile()) {
			ctx := context.WithValue(context.WithValue(r.Context(), routedKey{}, cfg), keyIDKey{}, keyID(cfg.Profile(), "ticket:"+grant.Subject))
			if s.accept != nil {
				ctx = lang.With(ctx, s.accept(cfg, r.Header.Get("Accept-Language")))
			}
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		s.keep(cfg)
		key := cfg.Getenv(serverconfig.APIKeyVariable)
		if len(key) < serverconfig.APIKeyLength {
			refuse(w, http.StatusUnauthorized, "api_key_unset", "Profile "+cfg.Profile()+" is missing an API key. Set "+
				serverconfig.APIKeyVariable+" to at least "+strconv.Itoa(serverconfig.APIKeyLength)+" characters in its .env file.")
			return
		}
		given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(key)) != 1 {
			log.Warn().Str("profile", cfg.Profile()).Str("from", r.RemoteAddr).Str("path", r.URL.Path).
				Msg("Rejected HTTP API request with invalid API key")
			refuse(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API key. Check "+
				serverconfig.APIKeyVariable+" in the profile .env file.")
			return
		}
		ctx := context.WithValue(context.WithValue(r.Context(), routedKey{}, cfg), keyIDKey{}, keyID(cfg.Profile(), key))
		if s.accept != nil {
			ctx = lang.With(ctx, s.accept(cfg, r.Header.Get("Accept-Language")))
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func New(cfg *config.Config) *Server {
	serverconfig.Register(cfg)
	s := &Server{config: cfg, Windows: newWindows(), Notices: newNotices()}
	s.control.set(StateStarting)
	// Tell device executors when a window that declared a device is gone.
	s.Windows.withdrawn = func(id string) {
		for _, registrant := range s.registrants {
			if taker, ok := registrant.(DeviceTaker); ok {
				taker.DeviceDeclared(id, nil)
			}
		}
	}
	s.Windows.attenders = s.attenders
	return s
}

// Profile returns the config for name, falling back to the request window's profile or the server's active profile.
func Profile(ctx context.Context, cfg *config.Config, name string) (*config.Config, error) {
	found, err := cfg.Serving(cmp.Or(strings.TrimSpace(name), Window(ctx)))
	if err != nil {
		// Remote config read errors indicate an unavailable store rather than a missing profile.
		if unavailable, ok := errors.AsType[*remote.UnavailableError](err); ok {
			return nil, Refuse(connect.CodeUnavailable, unavailable)
		}
		return nil, Refuse(connect.CodeNotFound, err)
	}
	return found, nil
}

// Services builds and returns the Connect server on first call after all registrants are registered.
func (s *Server) Services() *connect.Server {
	s.servicesOnce.Do(func() {
		s.services = connect.NewServer(s.spoken, public, windowed, s.guarded(s.guards(), s.reads()),
			s.presenced(s.presenceRoles(), s.attenders()), s.shared)
		s.Mount(s.services)
	})
	return s.services
}

// public translates Connect error causes and wraps non-Connect errors in the request language.
func public(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		err := next(ctx, spec, stream)
		if err == nil {
			return nil
		}
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return said(ctx, refused)
		}
		return connect.NewError(connect.CodeUnknown, lang.Of(ctx).Error(err)).WithCause(err)
	}
}

// handler builds the root HTTP handler with unauthenticated health probes, keyed HTTP API routes, and Basic-authenticated Connect services.
func (s *Server) handler(token string) http.Handler {
	mux := http.NewServeMux()
	connecthttp.Mount(mux, s.Services())
	// Ensure the active profile has an API key at startup when any HTTP API routes are registered.
	routes := http.NewServeMux()
	served := false
	s.Routes(routes, func(next http.Handler) http.Handler {
		served = true
		return s.keyed(next)
	})
	if served {
		s.keep(s.config)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == HealthPath || r.URL.Path == LivePath {
			s.probe(w, r, token)
			return
		}
		_, password, basic := r.BasicAuth()
		authorized := basic && subtle.ConstantTimeCompare([]byte(password), []byte(token)) == 1
		ticketed := false
		if !authorized {
			var err error
			if r, ticketed, err = s.granted(r); err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
		}
		// A password or an API key says nothing about the process presenting it: an agent process on this machine is held to what a
		// ticket would give it. A ticket was judged when it was minted.
		if _, pattern := routes.Handler(r); pattern != "" {
			if !ticketed && s.agentConnection(r) != 0 {
				refuse(w, http.StatusForbidden, "agent_process", agentHTTP)
				return
			}
			routes.ServeHTTP(w, r)
			return
		}
		if !authorized && !ticketed {
			w.Header().Set("WWW-Authenticate", `Basic realm="icebath"`)
			http.Error(w, "Invalid password. View the server password on the /server page.", http.StatusUnauthorized)
			return
		}
		if !ticketed {
			if agent := s.agentConnection(r); agent != 0 {
				r = r.WithContext(context.WithValue(r.Context(), grantKey{}, agentGrant(s.control.id(), agent)))
			}
		}
		if grant, ok := Granted(r.Context()); ok && grant.RefuseDrain && s.control.get() == StateDraining {
			http.Error(w, errDraining.Error(), http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Serve opens the local control channel, binds the configured address, serves HTTP and Connect endpoints until ctx is canceled,
// disarms the startup watchdog and tells systemd when it is ready.
func (s *Server) Serve(ctx context.Context) error {
	s.control.set(StateStarting)
	stopControl, err := s.startControl(ctx)
	if errors.Is(err, ErrControlConflict) {
		// A terminal window that hosts the folder hands it over to the server; another server keeps it.
		stopControl, err = s.takeOver(ctx)
	}
	if err != nil {
		if errors.Is(err, ErrControlConflict) {
			return err
		}
		log.Warn().Err(err).Msg("The local control channel could not be opened, so local clients cannot ask this server for tickets")
		stopControl = func() {}
	}
	defer stopControl()
	tickets, err := NewTickets(s.control.id(), s.config.Exists)
	if err != nil {
		return err
	}
	s.tickets.Store(tickets)
	defer func() {
		s.tickets.Store(nil)
		tickets.Revoke()
	}()
	tenure := newTenure(false)
	s.tenure.Store(tenure)
	defer s.tenure.CompareAndSwap(tenure, nil)
	// Terminals attached to this server hear it is leaving the moment it starts to stop, or stops serving on its own, so they attach to
	// the next host.
	defer whenDone(ctx, func() {
		s.control.set(StateDraining)
		tenure.end(false)
	})()
	listener, err := net.Listen("tcp", s.config.GetString(serverconfig.Address))
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w. Stop the process using that address or update Address in /server.",
			cast.ToString(s.config.Written(serverconfig.Address)), httpx.Unaddressed(err))
	}
	token := s.config.GetString(serverconfig.Token)
	if token == "" {
		token = strs.Random(32)
		if err := s.config.Set(serverconfig.Token, token); err != nil {
			listener.Close()
			return err
		}
	}
	guarded := s.handler(token)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	// Request contexts end when the server stops, at a stop or when it stops serving on its own, so open streams never hold up its
	// shutdown.
	served, endServed := context.WithCancel(ctx)
	defer endServed()
	httpServer := &http.Server{
		Handler:           guarded,
		Protocols:         protocols,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: streamsMost},
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return served },
		// Give each client connection its own link so a ticket redeemed on it authenticates the connection's later requests.
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context { return linked(ctx) },
	}

	shutdown := make(chan error, 1)
	stopShutdown := context.AfterFunc(ctx, func() {
		// The control channel answers draining before the listener closes, so a client that reads ready after it connected knows it
		// reached this server and not something that took the port over.
		s.control.set(StateDraining)
		shutdown <- httpServer.Shutdown(context.Background())
	})
	address, password := s.told(listener.Addr())
	s.mu.Lock()
	s.at, s.since = listener.Addr().String(), time.Now()
	s.mu.Unlock()
	// Disarm the startup watchdog once the listener is bound.
	launch.StartupOf(ctx).Disarm()
	// A stop that began meanwhile keeps the channel draining.
	s.control.ready()
	stopNotifying := s.notifyReady(ctx, listener.Addr())
	defer stopNotifying()
	defer func() {
		s.mu.Lock()
		s.at, s.since = "", time.Time{}
		s.mu.Unlock()
	}()
	// Always print the listening address to stderr while suppressing the duplicate log record on the terminal.
	fmt.Fprintln(os.Stderr, "icebath serving at "+address+". "+password+".")
	log.Info().Bool(logx.Told, true).Str("address", address).Str("password", password).Msg("serving")
	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		if stopShutdown() {
			// The listener failed with no stop under way: the requests it accepted end and the server shuts down as it does at a stop.
			endServed()
			httpServer.Shutdown(context.Background())
		} else {
			<-shutdown
		}
		return err
	}
	return <-shutdown
}

// whenDone runs f once, when ctx ends or when the returned function runs, whichever comes first. The returned function waits for f to
// finish, so nothing f does outlives its caller.
func whenDone(ctx context.Context, f func()) func() {
	var once sync.Once
	run := func() { once.Do(f) }
	stop := context.AfterFunc(ctx, run)
	return func() {
		stop()
		run()
	}
}

// told returns the display address (preserving env var references) and password hint without exposing the token.
func (s *Server) told(at net.Addr) (address, password string) {
	address = at.String()
	if written := cast.ToString(s.config.Written(serverconfig.Address)); config.Referencing(written) {
		address = written
	}
	return address, "Password is in /server. Link copies the client connection address"
}
