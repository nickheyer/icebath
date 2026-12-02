package server

import (
	"cmp"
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/models"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How often the relay looks at which profiles turn it on, and how long a listener takes to close
const (
	keepEvery    = 5 * time.Second
	shutdownWait = 5 * time.Second
)

// The relay: the providers of each profile that turns it on, served over HTTP at the profile's address to programs that hold a key of it,
// one listener for each such profile this icebath runs
type Relay struct {
	config      *config.Config
	providers   *provider.Registry
	credentials *credentials.Registry
	transports  *transport.Registry
	models      *models.Registry
	host        *runner.Runner

	mu sync.Mutex
	// Listeners by profile, and why a profile that turns the relay on has none
	listening map[string]*listener
	problems  map[string]string
	// The clients' files are read and written one at a time
	kept sync.Mutex
	// Requests each client sent in the last minute, by profile and name
	windows sync.Map
	// Told of each request served, for the measures of the install; nil until they are wired
	tell func(Served)
}

// One profile's listener: the server, the address it took and that address as the settings write it, and the lock that keeps it this
// icebath's
type listener struct {
	server           *http.Server
	address, written string
	release          func()
}

// Requests a client sent in the last minute
type window struct {
	mu   sync.Mutex
	sent []time.Time
}

// A request the relay served, as the measures count it
type Served struct {
	Profile string
	// chat, responses, messages or models
	Dialect string
	// ok, refused (the provider said no), denied (the relay said no), failed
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

// Has each request served told to the measures of the install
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

// The relay starts no runs: what it serves goes to the models alone
func (r *Relay) Sources() []runner.Source { return nil }

// The relay as a service of this icebath
func (r *Relay) Service() runner.Service {
	return runner.Service{Name: relayconfig.Name, Title: "Relay", About: "Serves the providers of the profiles that turn it on to programs that hold a key",
		Limit: 2 * shutdownWait, Claims: true}
}

// Keeps a listener for each profile this icebath runs that turns the relay on, now and every little while, and closes the others; every
// listener closes as the service stops
func (r *Relay) Start(ctx context.Context, _ *runner.Runner) error {
	defer r.closeAll()
	r.keep()
	return runner.Every(ctx, func() time.Duration { return keepEvery }, func(context.Context) error {
		r.keep()
		return nil
	})
}

// Why the relay does not serve a profile that turns it on, as a sentence; empty while it serves every one
func (r *Relay) Unready() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var problems []string
	for _, profile := range slices.Sorted(maps.Keys(r.problems)) {
		problems = append(problems, r.problems[profile])
	}
	return strings.Join(problems, " ")
}

// Address the profile's relay takes, and that address as the settings write it, every ${NAME} kept
func addresses(cfg *config.Config) (string, string) {
	return cmp.Or(strings.TrimSpace(cfg.GetString(relayconfig.Address)), relayconfig.DefaultAddress),
		cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(relayconfig.Address))), relayconfig.DefaultAddress)
}

// Whether the address is one only this computer reaches
func Loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && httpx.Loopback(host)
}

// File of the lock that keeps a profile's listener one icebath's
func lockPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), relayconfig.Folder, "listen.lock")
}

// Log of the requests a profile's relay served
func LogPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", relayconfig.LogName)
}

// Writes a line to the profile's log of the relay
func (r *Relay) log(cfg *config.Config, line string) {
	writer := logs.Lines(cfg, LogPath(cfg), true)
	defer writer.Close()
	writer.Write([]byte(line + "\n"))
}

// Opens the listener of each profile this icebath runs that turns the relay on, closes those of the others and of an address changed
func (r *Relay) keep() {
	wanted := map[string]bool{}
	for _, profile := range r.host.Scheduled() {
		cfg := r.config.In(profile)
		if !cfg.GetBool(relayconfig.Enabled) {
			continue
		}
		wanted[profile] = true
		r.open(cfg)
	}
	r.mu.Lock()
	var closing []*listener
	for profile, held := range r.listening {
		address, _ := addresses(r.config.In(profile))
		if !wanted[profile] || held.address != address {
			closing = append(closing, held)
			delete(r.listening, profile)
		}
	}
	for profile := range r.problems {
		if !wanted[profile] {
			delete(r.problems, profile)
		}
	}
	r.mu.Unlock()
	for _, held := range closing {
		held.close()
	}
}

// Takes the profile's address when no listener of it is open here and no other icebath holds it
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
		problem = fmt.Sprintf("The relay of %s does not take %s, which other computers reach, while Other computers is off.", profile, written)
		return
	}
	release, free, err := fsx.TryLock(lockPath(cfg))
	if err != nil {
		problem = fmt.Sprintf("The relay of %s could not take its lock: %v.", profile, err)
		return
	}
	if !free {
		// Another icebath of this computer serves the profile
		return
	}
	taken, err := net.Listen("tcp", address)
	if err != nil {
		release()
		problem = fmt.Sprintf("The relay of %s could not take %s: %v. Pick another Address under Relay in the settings.", profile, written,
			httpx.Unaddressed(err))
		return
	}
	server := &http.Server{Handler: r.handler(profile, taken.Addr().String()), ReadHeaderTimeout: 10 * time.Second}
	opened := &listener{server: server, address: address, written: written, release: release}
	r.mu.Lock()
	r.listening[profile] = opened
	r.mu.Unlock()
	r.log(cfg, "The relay takes requests at "+written+".")
	go func() {
		err := server.Serve(taken)
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		r.mu.Lock()
		if r.listening[profile] == opened {
			delete(r.listening, profile)
			r.problems[profile] = fmt.Sprintf("The relay of %s stopped: %v.", profile, httpx.Unaddressed(err))
		}
		r.mu.Unlock()
		opened.close()
	}()
}

// Stops taking requests, those under way given a moment to end, and lets the lock go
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

// Closes every listener
func (r *Relay) closeAll() {
	r.mu.Lock()
	held := r.listening
	r.listening = map[string]*listener{}
	r.mu.Unlock()
	for _, l := range held {
		l.close()
	}
}

// Stops the listener of the profile before its folder moves or goes; it opens again once this icebath runs the profile again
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

// Listeners of the relay open in this icebath, one for each profile it serves
func (r *Relay) Listening() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.listening)
}

// How the relay of the profile stands: whether it is on, where it takes requests as the settings write it, whether this icebath or another
// of the computer takes them there, and why it can't
type Standing struct {
	On, Listening, Here bool
	Address, Problem    string
}

// How the relay of the profile stands
func (r *Relay) Standing(cfg *config.Config) Standing {
	_, written := addresses(cfg)
	standing := Standing{On: cfg.GetBool(relayconfig.Enabled), Address: written}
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
		standing.Problem = "No icebath runs the profile " + cfg.Profile() + " now, so its relay takes no requests."
	}
	return standing
}
