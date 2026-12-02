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
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// File of the state of a profile in its folder: the server its windows run on, with that server's password, which no export carries
const file = "server.bin"

// How long a check that the server this process was set to run on answers waits
const reachWait = 5 * time.Second

// What icebath keeps between runs for each profile apart from its settings: the server its apps run on, which each profile sets for itself
// in a file of its folder only its user reads. A process reads the choice of its profile once as it starts and runs on that server until
// it ends, so a choice changed meanwhile, by it or by any other window, is for the windows started after
type State struct {
	config *config.Config

	mu sync.Mutex
	// Profile this process is on now
	profile string
	// Server this process runs on, empty for its own, read once as it started
	running string
	started bool
	// Why the server this process was set to run on did not answer or refused its password as it started, empty when it took it
	unreached string
	// How long the check as the process starts waits for that server, as the window's settings say; nil until handed over
	wait func() time.Duration
}

// Takes how long the check that the server this process was set to run on answers waits as the process starts
func (s *State) Waiting(wait func() time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wait = wait
}

func New(cfg *config.Config) *State {
	return &State{config: cfg}
}

// File of the profile's state, refused for a name of no profile
func (s *State) path(profile string) (string, error) {
	if !config.Named(profile) {
		return "", fmt.Errorf("%q is not the name of a profile.", profile)
	}
	return filepath.Join(s.config.ProfileDir(profile), file), nil
}

// Takes the profile in use from now on; the first, the profile this process starts on, names the server it runs on until it ends
func (s *State) Use(profile string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile = profile
	if s.started {
		return nil
	}
	backend, err := s.read(profile)
	if err != nil {
		return err
	}
	s.running, s.started = backend, true
	return nil
}

// Profile this process is on now
func (s *State) Profile() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.profile
}

// Server this process runs on, empty for icebath's own
func (s *State) Running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Why the server this process was set to run on could not be used as it started, empty when it could
func (s *State) Unreached() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unreached
}

// Checks that the server this process was set to run on answers and takes its password, keeping why when it does not
func (s *State) Reach(ctx context.Context) error {
	backend := s.Running()
	if backend == "" {
		return nil
	}
	s.mu.Lock()
	wait := reachWait
	if s.wait != nil {
		wait = max(s.wait(), time.Second)
	}
	s.mu.Unlock()
	err := reach(ctx, backend, s.config.In(s.Profile()).Getenv, wait)
	if err == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unreached = err.Error()
	return err
}

// Whether the server at the address answers and takes its password, asked through the proxy and with the authorities of the environment
// of the profile of the settings
func (s *State) Answers(ctx context.Context, cfg *config.Config, backend string) error {
	return reach(ctx, backend, cfg.Getenv, reachWait)
}

// Leaves the server this process was set to run on for this run, which runs on icebath's own instead
func (s *State) Leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = ""
}

// Whether the server answers and takes the password in its address within the wait, asked through the proxy and with the authorities of the
// environment of the profile set to run on it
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
		return fmt.Errorf("icebath can't reach the server at %s.", Address(backend))
	}
	response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("The server at %s refused the password.", Address(backend))
	}
	return nil
}

// Server the profile's apps run on from their next start, empty for icebath's own; the profile in use when none is named
func (s *State) Backend(profile string) (string, error) {
	if profile == "" {
		profile = s.Profile()
	}
	if !s.config.Exists(profile) {
		return "", fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", profile)
	}
	return s.read(profile)
}

// Sets the server the profile's apps run on from their next start, empty for icebath's own; the profile in use when none is named. What this
// process and the windows open now run on stays as it is
func (s *State) SetBackend(profile, backend string) error {
	if backend != "" {
		if u, err := url.Parse(backend); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("That is not the address of an icebath server. An address starts with http:// or https://, such as " +
				"http://192.168.1.20:" + serverconfig.Port + ".")
		}
	}
	if profile == "" {
		profile = s.Profile()
	}
	if profile == "" {
		return errors.New("No profile is in use, so icebath has nowhere to keep the server address.")
	}
	if !s.config.Exists(profile) {
		return fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", profile)
	}
	path, err := s.path(profile)
	if err != nil {
		return err
	}
	if backend == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	var data bytes.Buffer
	if err := gob.NewEncoder(&data).Encode(struct{ Backend string }{backend}); err != nil {
		return err
	}
	return fsx.Write(path, data.Bytes(), 0o600)
}

// Server the profile's file names, empty for none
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
		return "", fmt.Errorf("icebath can't read %s, the file where it keeps the server %s runs on: %w. Delete the file, then set the server again "+
			"in /server if you used one.", f.Name(), profile, err)
	}
	return read.Backend, nil
}

// Removes the state of a deleted profile, so a folder of it that could not be removed names no server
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

// Address of a server as a person reads it, its password left out
func Address(backend string) string {
	u, err := url.Parse(backend)
	if err != nil {
		return "that address"
	}
	u.User = nil
	return u.Redacted()
}
