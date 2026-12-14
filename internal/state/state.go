package state

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/nickheyer/icebath/v2/internal/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Per-profile server attachment file storing remote server URL and credentials (excluded from exports).
const file = "server.bin"

// Default timeout when checking server reachability.
const reachWait = 5 * time.Second

// State tracks per-profile remote server attachments and active terminal connection state.
type State struct {
	config *config.Config

	mu sync.Mutex
	// Active profile and connected server URL (empty when using the built-in server)
	profile, running string
	// True when running names this computer's local settings-folder server rather than a remote server
	local bool
	// Reason the configured remote server could not be reached on startup, or empty
	unreached string
	// Timeout provider for startup server checks, or nil
	wait func() time.Duration
	// Callbacks notified when a profile's server attachment changes
	changed []func(profile string)
}

// Waiting sets the timeout provider for server reachability checks.
func (s *State) Waiting(wait func() time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wait = wait
}

func New(cfg *config.Config) *State {
	return &State{config: cfg}
}

// path returns the profile's server attachment file path.
func (s *State) path(profile string) (string, error) {
	if !config.Named(profile) {
		return "", fmt.Errorf("%q is not a valid profile name.", profile)
	}
	return filepath.Join(s.config.ProfileDir(profile), file), nil
}

// Connected records the active profile, connected server URL, startup reachability error, and whether the server is local to this machine.
func (s *State) Connected(profile, running, unreached string, local ...bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	isLocal := len(local) > 0 && local[0]
	s.profile, s.running, s.unreached, s.local = profile, running, unreached, isLocal
}

// Profile returns the active profile name, falling back to the initial config profile.
func (s *State) Profile() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.profile == "" {
		return s.config.Profile()
	}
	return s.profile
}

// Running returns the connected server URL, or empty if using the built-in server.
func (s *State) Running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Local reports whether Running refers to this computer's local server rather than a remote server.
func (s *State) Local() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.local
}

// Unreached returns the startup error if the configured remote server was unreachable.
func (s *State) Unreached() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unreached
}

// OnChange registers a callback invoked when a profile's server attachment changes.
func (s *State) OnChange(fn func(profile string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = append(s.changed, fn)
}

// Reach verifies that backend responds and accepts its credentials using the profile's environment and configured timeout.
func (s *State) Reach(ctx context.Context, profile, backend string) error {
	s.mu.Lock()
	wait := reachWait
	if s.wait != nil {
		wait = max(s.wait(), time.Second)
	}
	s.mu.Unlock()
	return reach(ctx, backend, s.config.In(profile).Getenv, wait)
}

// Answers verifies that backend responds and accepts its credentials using the given config environment.
func (s *State) Answers(ctx context.Context, cfg *config.Config, backend string) error {
	return reach(ctx, backend, cfg.Getenv, reachWait)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// reach probes ServerService.Ping against backend with basic auth, disabled redirects, and the profile's proxy/CA environment.
func reach(ctx context.Context, backend string, env httpx.Env, wait time.Duration) error {
	u, err := url.Parse(backend)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	user := u.User
	u.User = nil
	transport := http.RoundTripper(httpx.Transport(env))
	if user != nil {
		base := transport
		transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			pw, _ := user.Password()
			clone.SetBasicAuth(user.Username(), pw)
			return base.RoundTrip(clone)
		})
	}
	httpClient := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	conn := connect.NewClient(connecthttp.NewTransport(httpClient, u.String()))
	resp, err := serverv1connect.NewServerServiceClient(conn).Ping(ctx, &serverv1.PingRequest{})
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			return fmt.Errorf("The server at %s rejected the password.", Address(backend))
		}
		return fmt.Errorf("icebath cannot reach the server at %s.", Address(backend))
	}
	if !resp.GetPong() {
		return fmt.Errorf("icebath cannot reach the server at %s.", Address(backend))
	}
	return nil
}

// Backend returns the configured remote server URL for profile (empty when using the built-in server).
func (s *State) Backend(profile string) (string, error) {
	if profile == "" {
		profile = s.Profile()
	}
	if !s.config.Exists(profile) {
		return "", fmt.Errorf("Profile %s does not exist. View profiles with /profiles.", profile)
	}
	return s.read(profile)
}

// SetBackend updates the remote server URL for profile, or clears it to restore the built-in server.
func (s *State) SetBackend(profile, backend string) error {
	if backend != "" {
		if u, err := url.Parse(backend); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("Invalid server address. Use http:// or https://, for example " +
				"http://192.168.1.20:" + serverconfig.Port + ".")
		}
	}
	if profile == "" {
		profile = s.Profile()
	}
	if profile == "" {
		return errors.New("Select a profile first; the server address is saved per profile.")
	}
	if !s.config.Exists(profile) {
		return fmt.Errorf("Profile %s does not exist. View profiles with /profiles.", profile)
	}
	path, err := s.path(profile)
	if err != nil {
		return err
	}
	if backend == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		var data bytes.Buffer
		if err := gob.NewEncoder(&data).Encode(struct{ Backend string }{backend}); err != nil {
			return err
		}
		if err := fsx.Write(path, data.Bytes(), 0o600); err != nil {
			return err
		}
	}
	s.mu.Lock()
	changed := slices.Clone(s.changed)
	s.mu.Unlock()
	for _, fn := range changed {
		fn(profile)
	}
	return nil
}

// read loads the remote server URL from profile's state file.
func (s *State) read(profile string) (string, error) {
	path, err := s.path(profile)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	}
	defer f.Close()
	var read struct{ Backend string }
	if err := gob.NewDecoder(f).Decode(&read); err != nil {
		return "", fmt.Errorf("Cannot read server config %s for profile %s: %w. Delete the file and reconfigure the server in /server.", f.Name(), profile, err)
	}
	return read.Backend, nil
}

// Delete removes a deleted profile's state file.
func (s *State) Delete(profile string) error {
	path, err := s.path(profile)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Address returns a redacted server URL suitable for display without credentials.
func Address(backend string) string {
	u, err := url.Parse(backend)
	if err != nil {
		return "that address"
	}
	u.User = nil
	return u.Redacted()
}
