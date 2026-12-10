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
	return &Server{config: cfg, Windows: newWindows(), Notices: newNotices()}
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
		s.services = connect.NewServer(s.spoken, public, windowed)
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
		if _, pattern := routes.Handler(r); pattern != "" {
			routes.ServeHTTP(w, r)
			return
		}
		if _, password, ok := r.BasicAuth(); !ok || subtle.ConstantTimeCompare([]byte(password), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="icebath"`)
			http.Error(w, "Invalid password. View the server password on the /server page.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Serve binds the configured address, serves HTTP and Connect endpoints until ctx is canceled, and disarms the startup watchdog.
func (s *Server) Serve(ctx context.Context) error {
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
	httpServer := &http.Server{
		Handler:           guarded,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		// Cancel in-flight request contexts on shutdown so open streams do not block server exit.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	shutdown := make(chan error, 1)
	go func() {
		<-ctx.Done()
		shutdown <- httpServer.Shutdown(context.Background())
	}()
	address, password := s.told(listener.Addr())
	s.mu.Lock()
	s.at, s.since = listener.Addr().String(), time.Now()
	s.mu.Unlock()
	// Disarm the startup watchdog once the listener is bound.
	launch.StartupOf(ctx).Disarm()
	defer func() {
		s.mu.Lock()
		s.at, s.since = "", time.Time{}
		s.mu.Unlock()
	}()
	// Always print the listening address to stderr while suppressing the duplicate log record on the terminal.
	fmt.Fprintln(os.Stderr, "icebath serving at "+address+". "+password+".")
	log.Info().Bool(logx.Told, true).Str("address", address).Str("password", password).Msg("serving")
	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-shutdown
}

// told returns the display address (preserving env var references) and password hint without exposing the token.
func (s *Server) told(at net.Addr) (address, password string) {
	address = at.String()
	if written := cast.ToString(s.config.Written(serverconfig.Address)); config.Referencing(written) {
		address = written
	}
	return address, "Password is in /server. Link copies the client connection address"
}
