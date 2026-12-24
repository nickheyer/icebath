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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/remote"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// Attendant is a registrant with plain HTTP routes that keep clients attached outside any window stream, such as the MCP endpoint's
// sessions and the agent desktop's viewers. The server counts those clients, so it neither ends nor suspends itself for idleness while
// one is attached.
type Attendant interface {
	// Attended reports how many clients the registrant's routes keep attached now, and when one was last active.
	Attended() (attached int, last time.Time)
}

// Attended totals what every Attendant registrant reports: how many clients the plain HTTP routes keep attached now, and when one was
// last active.
func (r *Registry) Attended() (int, time.Time) {
	total, last := 0, time.Time{}
	for _, registrant := range r.registrants {
		if attendant, ok := registrant.(Attendant); ok {
			n, at := attendant.Attended()
			total += n
			if at.After(last) {
				last = at
			}
		}
	}
	return total, last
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
	// Listening address, start timestamp and the password the listener accepts. Empty when not serving.
	mu       sync.Mutex
	at       string
	since    time.Time
	password string
	// Container account switched to at startup, or zero if no switch occurred.
	became Account
	// OS resource limits applied at startup, and whether Limit ran to apply them.
	limits  Limits
	limited bool
	// Language resolvers for window requests and HTTP API requests. Defaults to English when nil.
	speak  func(profile, named string) *lang.Language
	accept func(cfg *config.Config, accept string) *lang.Language
	// Instance ID and lifecycle state reported on the local control channel.
	control controlState
	// Single-use tickets for local clients, set while serving.
	tickets atomic.Pointer[Tickets]
	// Extends systemd's start deadline from Boot until the server reports ready.
	boot booting
	// The address Embed named for the listeners of a server a program runs in its own process, empty for their defaults. Nil until
	// Embed runs.
	embed atomic.Pointer[string]
	// The stretch of this process hosting its settings folder for the other clients of this computer, nil while it hosts nothing.
	tenure atomic.Pointer[Tenure]
	// The publication Host made of this embedded server to the other clients of its settings folder, nil while it publishes none.
	hosted atomic.Pointer[Hosted]
	// The publication whose clients share this embedded server's sessions: the one hosted holds, or one an icebath server took the folder
	// over from that still serves the clients attached to it. Nil when no publication shares its sessions.
	sharing atomic.Pointer[Hosted]
	// Set once Adopt made this process collect orphaned descendant processes, so End sweeps only what this server adopted.
	adopted atomic.Bool
	// Optional callback identifying agent-spawned processes running outside this process tree.
	spawned atomic.Pointer[func(pid int) bool]
	// Pending /confirm requests from unproven local callers.
	confirms confirms
	// Closed once Serve bound its listener (Listening). It is made the first time it is asked for, and closed once.
	listening     chan struct{}
	listeningMade sync.Once
	listened      sync.Once
}

// Listening is closed once Serve bound its listener and answers clients, so a program that runs this server in its own process knows
// when it serves.
func (s *Server) Listening() <-chan struct{} {
	return s.listens()
}

// listens returns the channel Listening hands out, made the first time it is asked for.
func (s *Server) listens() chan struct{} {
	s.listeningMade.Do(func() { s.listening = make(chan struct{}) })
	return s.listening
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

// Serving returns the address this server listens on and when it started listening: the listener Serve opened, or the listener of the
// publication Host made while it still serves clients. Zero values when it listens on no address.
func (s *Server) Serving() (string, time.Time) {
	at, since := s.bound()
	if at != "" {
		return at, since
	}
	if shared := s.sharing.Load(); shared != nil && !shared.drained.Load() {
		return shared.address, shared.since
	}
	return "", time.Time{}
}

// bound returns the address the listener of Serve is bound to and when it bound it, zero values while Serve listens nowhere.
func (s *Server) bound() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at, s.since
}

// Password returns the password the listener Serving names accepts: the one of the listener Serve opened, or the one of the
// publication Host made while it still serves clients. Empty when the server listens on no address or its listener takes no password.
func (s *Server) Password() string {
	s.mu.Lock()
	at, password := s.at, s.password
	s.mu.Unlock()
	if at != "" {
		return password
	}
	if shared := s.sharing.Load(); shared != nil && !shared.drained.Load() {
		return shared.password
	}
	return ""
}

// Embed says a program runs this server inside its own process: Serve and Host send no readiness to a service manager and print
// nothing, and both listen on listen when it is not empty. Serve listens on Address otherwise, and Host on a loopback port. The program
// calls it before Serve or Host.
func (s *Server) Embed(listen string) {
	listen = strings.TrimSpace(listen)
	s.embed.Store(&listen)
	// A start that asked a service manager for more time asks no more: that service manager runs the program, not this server.
	s.boot.end()
}

// Embedded reports whether Embed said a program runs this server inside its own process.
func (s *Server) Embedded() bool {
	return s.embed.Load() != nil
}

// listen returns the address Embed named for the listeners of this server, empty when it named none or never ran.
func (s *Server) listen() string {
	if listen := s.embed.Load(); listen != nil {
		return *listen
	}
	return ""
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

// confinedKey marks an HTTP API request authenticated by a profile's API key, and stores that profile.
type confinedKey struct{}

// confined returns the profile when a profile's API key authenticated the HTTP API request in ctx, and "" for any other request. Such
// a request acts for that profile only, like a connection with a ticket for one profile (Scoped, Reaches).
func confined(ctx context.Context) string {
	profile, _ := ctx.Value(confinedKey{}).(string)
	return profile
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
		// A profile's API key acts for that profile only, like a ticket for one profile, so rooms and every other check that calls Scoped
		// or Reaches hold the request to it.
		ctx = context.WithValue(ctx, confinedKey{}, cfg.Profile())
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

// The sentences a request gets when its context ended before its handler answered: its deadline passed, or it was stopped.
const (
	saidLate    = "The request ran out of time before the server answered it. Try again."
	saidStopped = "The request was stopped before the server answered it."
)

// public translates Connect error causes and wraps non-Connect errors in the request language. A context that ended keeps its code:
// DeadlineExceeded for a deadline that passed, and Canceled for a request that was stopped.
func public(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		err := next(ctx, spec, stream)
		if err == nil {
			return nil
		}
		if refused, ok := errors.AsType[*connect.Error](err); ok {
			return said(ctx, refused)
		}
		switch {
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
			return connect.NewError(connect.CodeDeadlineExceeded, saidLate).WithCause(err)
		case errors.Is(err, context.Canceled):
			return connect.NewError(connect.CodeCanceled, saidStopped).WithCause(err)
		}
		return connect.NewError(connect.CodeUnknown, lang.Of(ctx).Error(err)).WithCause(err)
	}
}

// agentRoute refuses a request to a plain HTTP route (the HTTP API, the MCP and editor endpoints, the desktop viewer, /metrics and the
// public status) from a process the agent started, whatever key or password it sends: a request with a ticket minted for such a process,
// or a request from this computer without a ticket when the agent started the process that owns its socket or the server cannot find
// that process.
const agentRoute = "Processes started by the agent cannot use this server's HTTP routes, even with a valid key, password or ticket. The " +
	"server also refuses a request from this computer when it cannot tell which program sent it. Send the request from a terminal you " +
	"opened outside icebath."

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
				// A refused ticket answers 401, except one that refuses a stopping server while the server stops, which answers 503 like the
				// drain check below.
				status := http.StatusUnauthorized
				if errors.Is(err, errDraining) {
					status = http.StatusServiceUnavailable
				}
				http.Error(w, err.Error(), status)
				return
			}
		}
		// While the server stops, every request on a connection that redeemed a ticket refusing a stopping server answers 503, on the plain
		// HTTP routes and the Connect routes alike.
		if grant, ok := Granted(r.Context()); ok && grant.RefuseDrain && s.control.get() == StateDraining {
			http.Error(w, errDraining.Error(), http.StatusServiceUnavailable)
			return
		}
		// A password or an API key says nothing about the process presenting it: an agent process on this machine is held to what a
		// ticket would give it. A ticket was judged when it was minted, and one minted for an agent process admits no HTTP route, whatever
		// key comes with it.
		if _, pattern := routes.Handler(r); pattern != "" {
			if grant, _ := Granted(r.Context()); grant.Agent || !ticketed && s.agentConnection(r) != 0 {
				refuse(w, http.StatusForbidden, "agent_process", agentRoute)
				return
			}
			routes.ServeHTTP(w, r)
			return
		}
		if !authorized && !ticketed {
			w.Header().Set("WWW-Authenticate", `Basic realm="icebath"`)
			http.Error(w, "Invalid password. Send /server from a client on the server's computer to see the password, or ask the "+
				"server's owner, who may set it with "+serverconfig.TokenVariable+".", http.StatusUnauthorized)
			return
		}
		if !ticketed {
			if agent := s.agentConnection(r); agent != 0 {
				r = r.WithContext(context.WithValue(r.Context(), grantKey{}, agentGrant(s.control.id(), agent)))
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// Serve opens the local control channel, binds the configured address (or the one Embed named), and serves HTTP and Connect endpoints
// until ctx is canceled. Once bound it disarms the startup watchdog ctx carries, if any, and, unless Embed ran, tells the service manager
// it is ready and prints where it serves to standard error.
func (s *Server) Serve(ctx context.Context) error {
	s.control.set(StateStarting)
	stopControl, err := s.startControl(ctx)
	if errors.Is(err, ErrControlConflict) {
		// An embedded server that hosts the folder hands it over to this server, and another server keeps it.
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
	// Clients attached to this server hear it is leaving the moment it starts to stop, or stops serving on its own, so they attach to the
	// next host.
	defer whenDone(ctx, func() {
		s.control.set(StateDraining)
		tenure.end(false)
	})()
	address, shown := s.config.GetString(serverconfig.Address), cast.ToString(s.config.Written(serverconfig.Address))
	remedy := "Stop the process using that address or change " + serverconfig.Address + "."
	if listen := s.listen(); listen != "" {
		address, shown, remedy = listen, listen, "Stop the process using that address, or give the server another address to listen on."
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("The icebath server could not listen on %s: %w. %s", shown, httpx.Unaddressed(err), remedy)
	}
	// The password comes from the environment the server starts in (serverconfig.TokenVariable), which is never saved, or else from the
	// saved one. A server with neither generates one and saves it for its next starts. One it cannot save, in a run that ignores the user
	// settings or a folder it cannot write, still serves until the server stops, so the server stays reachable and /server shows it.
	token := s.config.GetString(serverconfig.Token)
	if token == "" {
		token = strs.Random(32)
		if err := SavePassword(s.config, token); err != nil {
			log.Warn().Err(err).Msg("The server password generated for this start could not be saved, so the server takes it until " +
				"it stops and generates another at its next start. Set " + serverconfig.TokenVariable + " where the server starts to keep " +
				"one password")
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
	told, hint := s.told(listener.Addr())
	s.mu.Lock()
	s.at, s.since, s.password = listener.Addr().String(), time.Now(), token
	s.mu.Unlock()
	// Disarm the startup watchdog once the listener is bound. A context without one, as an embedded start's, disarms nothing.
	launch.StartupOf(ctx).Disarm()
	// A stop that began meanwhile keeps the channel draining.
	s.control.ready()
	// Whoever waits for this server to serve, such as a program that runs it in its own process, hears it now.
	s.listened.Do(func() { close(s.listens()) })
	stopNotifying := func() {}
	if !s.Embedded() {
		stopNotifying = s.notifyReady(ctx, listener.Addr())
	}
	defer stopNotifying()
	defer func() {
		s.mu.Lock()
		s.at, s.since, s.password = "", time.Time{}, ""
		s.mu.Unlock()
	}()
	if s.Embedded() {
		// The standard error of a program that runs this server is that program's own.
		log.Info().Str("address", told).Str("hint", hint).Msg("serving")
	} else {
		// The address always reaches standard error, and the log record of it is kept off the console so it is not said twice.
		fmt.Fprintln(os.Stderr, "icebath serving at "+told+". "+hint+".")
		log.Info().Bool(logx.Told, true).Str("address", told).Str("hint", hint).Msg("serving")
	}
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

// told returns the address a starting server says it serves at, keeping the environment variable references of the Address setting the
// listener follows, and the sentence that says where to find the password, which never holds the password itself.
func (s *Server) told(at net.Addr) (address, hint string) {
	address = at.String()
	if written := cast.ToString(s.config.Written(serverconfig.Address)); config.Referencing(written) && s.listen() == "" {
		address = written
	}
	return address, "Send /server from your icebath client for the password, or /server link for the link a client on another computer " +
		"connects with"
}
