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

// Router is a registrant that serves plain HTTP beside the services, for example the API that other programs use to reach the agent
type Router interface {
	// Routes adds the registrant's routes to the mux. keyed wraps a handler so that it answers only a request with the API key for the
	// profile that the request names. The handler reads the settings for that profile with Routed
	Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler)
}

// Routes adds every registrant's plain HTTP routes to the mux
func (r *Registry) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, registrant := range r.registrants {
		if router, ok := registrant.(Router); ok {
			router.Routes(mux, keyed)
		}
	}
}

type Server struct {
	Registry
	// The windows that reach this server, and what it has to tell the user on each profile
	Windows *Windows
	Notices *Notices
	config  *config.Config
	// The services, made once every feature registered, the first time they are asked for
	services     *connect.Server
	servicesOnce sync.Once
	// Profiles by name with an HTTP API key that this run made or checked
	keys sync.Map
	// This process's listening address and the time it began to serve. Both are empty while the process does not serve
	mu    sync.Mutex
	at    string
	since time.Time
	// Account this process became when it started as root in the container image. It is zero when the process kept its own account
	became Account
	// The file and arena limits that Limit got from the system for the values in the settings
	limits Limits
	// The language for a window request, by its profile and the language it names, and the language for an HTTP API request, by the
	// languages it accepts. Both are nil until the languages host passes them in, and requests use English until then
	speak  func(profile, named string) *lang.Language
	accept func(cfg *config.Config, accept string) *lang.Language
}

// Serving returns this process's listening address and the time it began to serve. Both are empty while the process does not serve
func (s *Server) Serving() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at, s.since
}

type routedKey struct{}

// keyIDKey carries the id of the HTTP API key a request was let through with
type keyIDKey struct{}

// KeyID returns the id of the HTTP API key that keyed let the request through with: who the request comes from as an API client, which
// the agent admits its messages for. The id is a digest of the profile and the key and never holds the key, so a rotated key, or the
// same key in another profile, is another client. It returns an empty id when keyed did not check the request
func KeyID(ctx context.Context) string {
	id, _ := ctx.Value(keyIDKey{}).(string)
	return id
}

// keyID returns the id of the HTTP API key of the profile: the first 16 bytes of the SHA-256 digest of the profile, a zero byte and the
// key, in hex
func keyID(profile, key string) string {
	sum := sha256.Sum256([]byte(profile + "\x00" + key))
	return hex.EncodeToString(sum[:16])
}

// Routed returns the settings for the profile that an HTTP API request names, once keyed checked the request key for that profile. It
// returns nil when keyed did not check the request
func Routed(ctx context.Context) *config.Config {
	cfg, _ := ctx.Value(routedKey{}).(*config.Config)
	return cfg
}

// keep makes the HTTP API key for a profile once per run, the first time a request asks the API for that profile, and saves the key in
// the profile's .env unless the environment already supplies one. It first removes an empty .env line that would hide the server's
// startup key. It logs a key set in both places, and a key that is too short
func (s *Server) keep(cfg *config.Config) {
	if _, done := s.keys.LoadOrStore(cfg.Profile(), true); done {
		return
	}
	given, started := os.LookupEnv(serverconfig.APIKeyVariable)
	written, kept := cfg.Dotenv()[serverconfig.APIKeyVariable]
	switch {
	case !started || given == "" || !kept:
		// The server started without a key, or the .env has no line for the key, so the two cannot conflict
	case written == "":
		// An empty .env line, for example a line from a template, would hide the server's startup key
		if _, err := cfg.RemoveEnv(serverconfig.APIKeyVariable); err != nil {
			log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("An empty " + serverconfig.APIKeyVariable + " line in the profile's .env " +
				"hides the server's startup key, and it could not be removed")
		} else {
			log.Info().Str("profile", cfg.Profile()).Msg("An empty " + serverconfig.APIKeyVariable + " line in the profile's .env, which " +
				"hid the server's startup key, was removed")
		}
	case written != given:
		log.Warn().Str("profile", cfg.Profile()).Msg(serverconfig.APIKeyVariable + " is set both where the server was started and in the " +
			"profile's .env, and the .env wins")
	}
	if key := cfg.Getenv(serverconfig.APIKeyVariable); key != "" {
		if len(key) < serverconfig.APIKeyLength {
			log.Warn().Str("profile", cfg.Profile()).Msgf("The HTTP API key is shorter than %d characters, so the API refuses "+
				"every request until %s is set to a longer key", serverconfig.APIKeyLength, serverconfig.APIKeyVariable)
		}
		return
	}
	if err := cfg.SaveEnv(serverconfig.APIKeyVariable, strs.Random(32)); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).
			Msg("The HTTP API key could not be saved, so the API refuses every request until " + serverconfig.APIKeyVariable + " is set")
	}
}

// refuse answers an HTTP API request without a valid key for its profile, in the error shape that OpenAI clients read
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="icebath"`)
	}
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error", "param": nil, "code": code}})
	w.Write(body)
}

// keyed lets a request through only with the key for the profile that the request names: the profile in the path, otherwise the server's
// start profile. The first request for a profile makes its key. A profile with a missing or too short key refuses every request
func (s *Server) keyed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.config
		if name := r.PathValue("profile"); name != "" {
			found, err := s.config.Of(name)
			if err != nil {
				refuse(w, http.StatusNotFound, "profile_not_found", "There is no profile named "+name+".")
				return
			}
			cfg = found
		}
		s.keep(cfg)
		key := cfg.Getenv(serverconfig.APIKeyVariable)
		if len(key) < serverconfig.APIKeyLength {
			refuse(w, http.StatusUnauthorized, "api_key_unset", "The profile "+cfg.Profile()+" has no key for the API. Set "+
				serverconfig.APIKeyVariable+" to a key with "+strconv.Itoa(serverconfig.APIKeyLength)+" characters or more in the profile's .env.")
			return
		}
		given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(key)) != 1 {
			log.Warn().Str("profile", cfg.Profile()).Str("from", r.RemoteAddr).Str("path", r.URL.Path).
				Msg("An HTTP API request did not have a valid key for the profile")
			refuse(w, http.StatusUnauthorized, "invalid_api_key", "The API key is wrong. A profile's key is "+
				serverconfig.APIKeyVariable+" in its .env.")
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

// Profile returns the settings for the profile that a request names. A request without a profile name uses its window's profile, and
// otherwise this process's own profile. A profile that does not exist gets a not-found error
func Profile(ctx context.Context, cfg *config.Config, name string) (*config.Config, error) {
	found, err := cfg.Serving(cmp.Or(strings.TrimSpace(name), Window(ctx)))
	if err != nil {
		// Remote settings that can't be read now are an outage, not a missing profile
		if unavailable, ok := errors.AsType[*remote.UnavailableError](err); ok {
			return nil, Refuse(connect.CodeUnavailable, unavailable)
		}
		return nil, Refuse(connect.CodeNotFound, err)
	}
	return found, nil
}

// Services returns the services every feature registered. It makes them the first time something asks and returns the same services
// after that. Only a caller that runs after every feature registered asks for them
func (s *Server) Services() *connect.Server {
	s.servicesOnce.Do(func() {
		s.services = connect.NewServer(s.spoken, public, windowed)
		s.Mount(s.services)
	})
	return s.services
}

// public words the error from a failed request in the request language. A refusal with a cause that carries messages says them in that
// language, and any other error becomes a refusal that does the same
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

// handler answers every request the server takes. The health and liveness probes work without a password. The routes that other
// programs use to reach the agent each need the key for their profile, and the services need the server password
func (s *Server) handler(token string) http.Handler {
	mux := http.NewServeMux()
	connecthttp.Mount(mux, s.Services())
	// The HTTP API is served beside the services, and each request needs its profile's key. When the server has API routes, it makes the
	// key for its start profile at once. Every other profile gets its key the first time a request names that profile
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
			http.Error(w, "The password is wrong. This server's password is on its page in /server.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// Serve listens at the address in the settings and serves the services and the HTTP API until ctx ends. Once it listens, it disarms the
// startup watchdog that the context carries
func (s *Server) Serve(ctx context.Context) error {
	listener, err := net.Listen("tcp", s.config.GetString(serverconfig.Address))
	if err != nil {
		return fmt.Errorf("icebath can't serve at %s: %w. Stop the program that uses the address, or change Address in /server.",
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
		// Request work ends when the server stops, so a stream that a program or a window keeps open never delays the stop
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
	// The server listens, so the startup watchdog that main.go armed for icebath server disarms. Every request context comes from ctx, so a
	// later lease or kick from a request finds the watchdog disarmed and does nothing
	launch.StartupOf(ctx).Disarm()
	defer func() {
		s.mu.Lock()
		s.at, s.since = "", time.Time{}
		s.mu.Unlock()
	}()
	// The terminal always shows where the server serves, regardless of the log records it shows. The log keeps the same line as a record
	// that the terminal never shows, so the user reads the address once
	fmt.Fprintln(os.Stderr, "icebath serves at "+address+". "+password+".")
	log.Info().Bool(logx.Told, true).Str("address", address).Str("password", password).Msg("serving")
	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-shutdown
}

// told returns what the server prints when it starts, on the terminal and in the log: the listening address, or the address text from the
// settings when that text references a variable, and the place where the user finds the password, never the password itself
func (s *Server) told(at net.Addr) (address, password string) {
	address = at.String()
	if written := cast.ToString(s.config.Written(serverconfig.Address)); config.Referencing(written) {
		address = written
	}
	return address, "Password in /server, whose Link copies the address an app connects with"
}
