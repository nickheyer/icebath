package server

import (
	"cmp"
	"context"
	"crypto/subtle"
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

// Registrant that serves plain HTTP beside the services, such as the API other programs speak to the agent in
type Router interface {
	// Adds what it serves to the mux. Keyed wraps a handler so that it answers only a request that carries the API key of the profile
	// the request names, whose settings the handler reads with Routed
	Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler)
}

// Adds what every registrant serves as plain HTTP to the mux
func (r *Registry) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, registrant := range r.registrants {
		if router, ok := registrant.(Router); ok {
			router.Routes(mux, keyed)
		}
	}
}

type Server struct {
	Registry
	// The windows that reach this server, and what it has to tell the person on each profile
	Windows *Windows
	Notices *Notices
	config  *config.Config
	// The services, made once every feature registered, the first time they are asked for
	services     *connect.Server
	servicesOnce sync.Once
	// Profiles whose key of the HTTP API was made or checked this run, by name
	keys sync.Map
	// Address this process listens at as the server and since when, empty while it does not serve
	mu    sync.Mutex
	at    string
	since time.Time
	// Account this process became as it started as root in the container image, zero for none
	became Account
	// What the system let the process have of the files and arenas the settings ask, as Limit left it
	limits Limits
	// The language a request of a window speaks, by the profile it works on and the language it names, and a request of the HTTP API, by
	// the languages it accepts; nil until the languages host hands them over, English meanwhile
	speak  func(profile, named string) *lang.Language
	accept func(cfg *config.Config, accept string) *lang.Language
}

// Address this process serves at and since when; empty while it does not serve
func (s *Server) Serving() (string, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.at, s.since
}

type routedKey struct{}

// Settings of the profile a request of the HTTP API names, which keyed checked the key of; nil for any other request
func Routed(ctx context.Context) *config.Config {
	cfg, _ := ctx.Value(routedKey{}).(*config.Config)
	return cfg
}

// Makes the profile's HTTP API key once per run, the first time the API is asked for the profile, and saves it in the profile's .env,
// unless the environment already supplies one. An empty .env line that would hide the server's own key is removed first; a key set in
// both places, or one too short, is logged
func (s *Server) keep(cfg *config.Config) {
	if _, done := s.keys.LoadOrStore(cfg.Profile(), true); done {
		return
	}
	given, started := os.LookupEnv(serverconfig.APIKeyVariable)
	written, kept := cfg.Dotenv()[serverconfig.APIKeyVariable]
	switch {
	case !started || given == "" || !kept:
		// The server was given no key, or the .env sets none: nothing stands between them
	case written == "":
		// An empty line of the .env, such as one a template left, would hide the key the server was started with
		if _, err := cfg.RemoveEnv(serverconfig.APIKeyVariable); err != nil {
			log.Warn().Err(err).Str("profile", cfg.Profile()).Msg("An empty " + serverconfig.APIKeyVariable + " line of the profile's .env " +
				"hides the key the server was started with, and it could not be taken out")
		} else {
			log.Info().Str("profile", cfg.Profile()).Msg("An empty " + serverconfig.APIKeyVariable + " line of the profile's .env, which " +
				"hid the key the server was started with, was taken out")
		}
	case written != given:
		log.Warn().Str("profile", cfg.Profile()).Msg(serverconfig.APIKeyVariable + " is set both where the server was started and in the " +
			"profile's .env, and the .env wins")
	}
	if key := cfg.Getenv(serverconfig.APIKeyVariable); key != "" {
		if len(key) < serverconfig.APIKeyLength {
			log.Warn().Str("profile", cfg.Profile()).Msgf("The key of the HTTP API is shorter than %d characters, so the API answers "+
				"nobody until %s holds a longer one", serverconfig.APIKeyLength, serverconfig.APIKeyVariable)
		}
		return
	}
	if err := cfg.SaveEnv(serverconfig.APIKeyVariable, strs.Random(32)); err != nil {
		log.Warn().Err(err).Str("profile", cfg.Profile()).
			Msg("The key of the HTTP API could not be kept, so the API answers nobody until " + serverconfig.APIKeyVariable + " is set")
	}
}

// Answers a request of the HTTP API that carried no key the profile takes, in the shape an OpenAI client reads
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="icebath"`)
	}
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": message, "type": "invalid_request_error", "param": nil, "code": code}})
	w.Write(body)
}

// Lets a request through only with the key of the profile it names (the path's profile, else the server's start profile). The first
// request for a profile makes its key; a profile whose key is missing or too short answers nobody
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
				serverconfig.APIKeyVariable+" to a key of "+strconv.Itoa(serverconfig.APIKeyLength)+" characters or more in the .env of the profile.")
			return
		}
		given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !bearer || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(given)), []byte(key)) != 1 {
			log.Warn().Str("profile", cfg.Profile()).Str("from", r.RemoteAddr).Str("path", r.URL.Path).
				Msg("A request of the HTTP API carried no key the profile takes")
			refuse(w, http.StatusUnauthorized, "invalid_api_key", "The API key is wrong. The key of a profile is "+
				serverconfig.APIKeyVariable+" in the .env of the profile.")
			return
		}
		ctx := context.WithValue(r.Context(), routedKey{}, cfg)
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

// Settings of the profile a request names; when it names none, the one its window is on, else the one the process started on. A profile
// that is not there is not found
func Profile(ctx context.Context, cfg *config.Config, name string) (*config.Config, error) {
	found, err := cfg.Of(cmp.Or(strings.TrimSpace(name), Window(ctx)))
	if err != nil {
		return nil, Refuse(connect.CodeNotFound, err)
	}
	return found, nil
}

// The services every feature registered, made the first time they are asked for and the same from then on; asked for only once every
// feature registered
func (s *Server) Services() *connect.Server {
	s.servicesOnce.Do(func() {
		s.services = connect.NewServer(s.spoken, public, windowed)
		s.Mount(s.services)
	})
	return s.services
}

// Says the error of a failed request in the language of the request: a refusal whose cause holds messages says them in it, any other
// error is a refusal of its own that does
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

// What answers the requests the server takes: whether icebath is well, which asks no password, the routes other programs speak to the
// agent in, each under the key of its profile, and the services, under the password of the server
func (s *Server) handler(token string) http.Handler {
	mux := http.NewServeMux()
	connecthttp.Mount(mux, s.Services())
	// The HTTP API is served beside the services, each request under the key of its profile. When the server has API routes, the key of the
	// profile it started on is made now; every other profile's key is made the first time a request names that profile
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
			http.Error(w, "The password is wrong. The password of this server is on its page in /server.", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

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
		// What a request does ends as the server stops, so a stream a program or a window keeps open does not hold the stop up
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
	defer func() {
		s.mu.Lock()
		s.at, s.since = "", time.Time{}
		s.mu.Unlock()
	}()
	// Whoever started the server reads where it serves on the terminal, whatever the terminal shows of the log, and the log keeps it as
	// a record the terminal never shows, so it is read once
	fmt.Fprintln(os.Stderr, "icebath serves at "+address+". "+password+".")
	log.Info().Bool(logx.Told, true).Str("address", address).Str("password", password).Msg("serving")
	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-shutdown
}

// What the server says as it starts, on the terminal and in the log: the address it serves at, which is the address as it is written
// when a reference in it names a variable, and where the password apps connect with is found, never the password itself
func (s *Server) told(at net.Addr) (address, password string) {
	address = at.String()
	if written := cast.ToString(s.config.Written(serverconfig.Address)); config.Referencing(written) {
		address = written
	}
	return address, "Password in /server, whose Link copies the address an app connects with"
}
