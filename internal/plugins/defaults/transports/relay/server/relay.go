package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/models"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Polling interval for profile listener reconciliation and graceful shutdown timeout.
const (
	keepEvery    = 5 * time.Second
	shutdownWait = 5 * time.Second
)

// Relay exposes enabled profiles' providers over HTTP to authorized local or network clients.
type Relay struct {
	config      *config.Config
	providers   *provider.Registry
	credentials *credentials.Registry
	transports  *transport.Registry
	models      *models.Registry
	host        *runner.Runner

	mu sync.Mutex
	// Active HTTP listeners and startup errors keyed by profile.
	listening map[string]*listener
	problems  map[string]string
	// Serializes client file reads and writes.
	kept sync.Mutex
	// Per-client rate-limit sliding windows keyed by profile and client name.
	windows sync.Map
	// Optional callback notified after each handled request.
	tell func(Served)
}

// listener stores an active profile HTTP server and its lock release handle.
type listener struct {
	server           *http.Server
	address, written string
	release          func()
}

// window tracks request timestamps within the last minute for rate limiting.
type window struct {
	mu   sync.Mutex
	sent []time.Time
}

// Served records telemetry for a completed relay request.
type Served struct {
	Profile string
	// chat, responses, messages or models
	Dialect string
	// ok, refused (provider rejected), denied (relay rejected), or failed.
	Outcome  string
	Provider string
	Usage    *provider.Usage
	Seconds  float64
}

func New(cfg *config.Config, providers *provider.Registry, accounts *credentials.Registry, transports *transport.Registry, listing *models.Registry,
	host *runner.Runner) *Relay {
	return &Relay{config: cfg, providers: providers, credentials: accounts, transports: transports, models: listing, host: host,
		listening: map[string]*listener{}, problems: map[string]string{}}
}

// Telling registers a telemetry callback for completed relay requests.
func (r *Relay) Telling(tell func(Served)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tell = tell
}

func (r *Relay) told(served Served) {
	r.mu.Lock()
	tell := r.tell
	r.mu.Unlock()
	if tell != nil {
		tell(served)
	}
}

// Sources returns nil because the relay does not schedule background runs.
func (r *Relay) Sources() []runner.Source { return nil }

// Service returns the runner service definition for the relay.
func (r *Relay) Service() runner.Service {
	return runner.Service{Name: relayconfig.Name, Title: "Relay", About: "Exposes profile providers over HTTP to clients with relay keys",
		Limit: 2 * shutdownWait, Claims: true}
}

// Start reconciles profile listeners on keepEvery intervals until ctx is canceled.
func (r *Relay) Start(ctx context.Context, _ *runner.Runner) error {
	defer r.closeAll()
	r.keep()
	return runner.Every(ctx, func() time.Duration { return keepEvery }, func(context.Context) error {
		r.keep()
		return nil
	})
}

// Unready returns a combined error string for any enabled profile with a listener that failed to start.
func (r *Relay) Unready() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var problems []string
	for _, profile := range slices.Sorted(maps.Keys(r.problems)) {
		problems = append(problems, r.problems[profile])
	}
	return strings.Join(problems, " ")
}

// addresses returns the expanded listen address and its raw configured form.
func addresses(cfg *config.Config) (string, string) {
	return strings.TrimSpace(cfg.GetString(relayconfig.Address)), strings.TrimSpace(cast.ToString(cfg.Written(relayconfig.Address)))
}

// Loopback reports whether address resolves to a loopback interface.
func Loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && httpx.Loopback(host)
}

// lockPath returns the path to the profile's listener lock file.
func lockPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), relayconfig.Folder, "listen.lock")
}

// LogPath returns the path to the profile's relay log file.
func LogPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", relayconfig.LogName)
}

// log appends a line to the profile's relay log.
func (r *Relay) log(cfg *config.Config, line string) {
	writer := logs.Lines(cfg, LogPath(cfg), true)
	defer writer.Close()
	writer.Write([]byte(line + "\n"))
}

// keep closes disabled or readdressed listeners before starting listeners for enabled scheduled profiles.
func (r *Relay) keep() {
	wanted := map[string]string{}
	var enabled []*config.Config
	for _, profile := range r.host.Scheduled() {
		cfg := r.config.In(profile)
		if !cfg.GetBool(relayconfig.Enabled) {
			continue
		}
		address, _ := addresses(cfg)
		wanted[profile] = address
		enabled = append(enabled, cfg)
	}
	r.mu.Lock()
	var closing []*listener
	for profile, held := range r.listening {
		if address, ok := wanted[profile]; !ok || held.address != address {
			closing = append(closing, held)
			delete(r.listening, profile)
		}
	}
	for profile := range r.problems {
		if _, ok := wanted[profile]; !ok {
			delete(r.problems, profile)
		}
	}
	r.mu.Unlock()
	for _, held := range closing {
		held.close()
	}
	for _, cfg := range enabled {
		r.open(cfg)
	}
}

// open starts the HTTP listener for cfg's profile if not already active.
func (r *Relay) open(cfg *config.Config) {
	profile := cfg.Profile()
	address, written := addresses(cfg)
	r.mu.Lock()
	held := r.listening[profile]
	r.mu.Unlock()
	if held != nil && held.address == address {
		return
	}
	problem := ""
	defer func() {
		r.mu.Lock()
		if problem == "" {
			delete(r.problems, profile)
		} else {
			r.problems[profile] = problem
		}
		r.mu.Unlock()
	}()
	if !Loopback(address) && !cfg.GetBool(relayconfig.Remote) {
		problem = fmt.Sprintf("Relay for %s cannot listen on non-loopback address %s while Remote access is disabled.", profile, written)
		return
	}
	release, free, err := fsx.TryLock(lockPath(cfg))
	if err != nil {
		problem = fmt.Sprintf("Relay for %s failed to acquire lock: %v.", profile, err)
		return
	}
	if !free {
		// Another icebath instance already serves this profile.
		return
	}
	taken, err := net.Listen("tcp", address)
	if err != nil {
		release()
		problem = fmt.Sprintf("Relay for %s failed to listen on %s: %v. Choose another Address under Relay in settings.", profile, written,
			httpx.Unaddressed(err))
		return
	}
	server := &http.Server{Handler: r.handler(profile, taken.Addr().String()), ReadHeaderTimeout: 10 * time.Second}
	opened := &listener{server: server, address: address, written: written, release: release}
	r.mu.Lock()
	r.listening[profile] = opened
	r.mu.Unlock()
	r.log(cfg, "Relay listening on "+written+".")
	go func() {
		err := accepting(server, taken)
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		r.mu.Lock()
		if r.listening[profile] == opened {
			delete(r.listening, profile)
			r.problems[profile] = fmt.Sprintf("Relay for %s stopped: %s.", profile, strings.TrimSuffix(httpx.Unaddressed(err).Error(), "."))
		}
		r.mu.Unlock()
		opened.close()
	}()
}

// accepting runs server on taken until it closes. A panic in the accept loop ends the listener with a *transport.CrashError instead of
// ending icebath; net/http itself recovers a panic inside a single request.
func accepting(server *http.Server, taken net.Listener) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = transport.Crashed("serving relay requests", p)
		}
	}()
	return server.Serve(taken)
}

// close gracefully shuts down the HTTP server and releases the listener lock.
func (l *listener) close() {
	stop, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	if err := l.server.Shutdown(stop); err != nil {
		l.server.Close()
	}
	if l.release != nil {
		l.release()
	}
}

// closeAll shuts down all active profile listeners.
func (r *Relay) closeAll() {
	r.mu.Lock()
	held := r.listening
	r.listening = map[string]*listener{}
	r.mu.Unlock()
	for _, l := range held {
		l.close()
	}
}

// Stop shuts down the listener for profile before profile directory changes.
func (r *Relay) Stop(profile string) error {
	r.mu.Lock()
	held := r.listening[profile]
	delete(r.listening, profile)
	r.mu.Unlock()
	if held != nil {
		held.close()
	}
	return nil
}

// Listening returns the number of active profile listeners in this process.
func (r *Relay) Listening() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.listening)
}

// Standing describes the relay's current configuration and listener status for a profile.
type Standing struct {
	On, Listening, Here bool
	Address, Problem    string
	// Base URL applications send their requests to, built from the expanded address.
	URL string
}

// BaseURL is where a relay listening at address serves its OpenAI and Anthropic compatible routes.
func BaseURL(address string) string {
	return "http://" + address + "/v1"
}

// Standing returns the current relay status for cfg's profile.
func (r *Relay) Standing(cfg *config.Config) Standing {
	expanded, written := addresses(cfg)
	standing := Standing{On: cfg.GetBool(relayconfig.Enabled), Address: written, URL: BaseURL(expanded)}
	r.mu.Lock()
	_, standing.Here = r.listening[cfg.Profile()]
	standing.Problem = r.problems[cfg.Profile()]
	r.mu.Unlock()
	standing.Listening = standing.Here
	if !standing.Here && standing.On {
		if release, free, err := fsx.TryLock(lockPath(cfg)); err == nil {
			if free {
				release()
			} else {
				standing.Listening = true
			}
		}
	}
	if standing.On && !standing.Listening && standing.Problem == "" && !r.host.Claimed(cfg.Profile()) {
		standing.Problem = "No running icebath process manages profile " + cfg.Profile() + ", so its relay is inactive."
	}
	return standing
}
