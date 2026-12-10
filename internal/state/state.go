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

	"github.com/nickheyer/icebath/v2/internal/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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

// Connected records the active profile, connected server URL, and any startup reachability error.
func (s *State) Connected(profile, running, unreached string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile, s.running, s.unreached = profile, running, unreached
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

// Running returns the connected remote server URL, or empty if using the built-in server.
func (s *State) Running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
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

// reach performs an HTTP check against backend with basic auth and the profile's proxy/CA environment.
func reach(ctx context.Context, backend string, env httpx.Env, wait time.Duration) error {
	u, err := url.Parse(backend)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	user := u.User
	u.User = nil
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if password, ok := user.Password(); ok {
		request.SetBasicAuth(user.Username(), password)
	}
	response, err := httpx.Client(env, 0).Do(request)
	if err != nil {
		return fmt.Errorf("icebath cannot reach the server at %s.", Address(backend))
	}
	response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("The server at %s rejected the password.", Address(backend))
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
