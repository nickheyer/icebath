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

// File of the state of a profile in its folder: the server its windows run on, with that server's password, which no export carries
const file = "server.bin"

// How long a check that a server answers waits when the window's settings say nothing
const reachWait = 5 * time.Second

// What icebath keeps for each profile apart from its settings: the server the windows of this computer on it run on, which each profile sets
// for itself in a file of its folder only its user reads. The terminal's window connects to the server its profile names as it starts and
// again whenever it switches to a profile that names another, or the person sets another for its profile
type State struct {
	config *config.Config

	mu sync.Mutex
	// Profile the window of this terminal is on and the server it runs on now, empty for this terminal's own
	profile, running string
	// Why the server the window's profile names did not answer or refused its password as the window connected, empty when it took it
	unreached string
	// How long the check as the window connects waits for that server, as the window's settings say; nil until handed over
	wait func() time.Duration
	// Told of each profile whose server is set, so a window on it connects again
	changed []func(profile string)
}

// Takes how long the check that a server answers waits as the window connects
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

// Says the window of this terminal is on the profile and runs on the server, empty for this terminal's own, and why the server its profile
// names could not be used, empty when it could
func (s *State) Connected(profile, running, unreached string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profile, s.running, s.unreached = profile, running, unreached
}

// Profile the window of this terminal is on, the one the process started on before the window connects
func (s *State) Profile() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.profile == "" {
		return s.config.Profile()
	}
	return s.profile
}

// Server the window of this terminal runs on, empty for this terminal's own
func (s *State) Running() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// Why the server the window's profile names could not be used as the window connected, empty when it could
func (s *State) Unreached() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unreached
}

// Has fn told of each profile whose server is set from now on
func (s *State) OnChange(fn func(profile string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changed = append(s.changed, fn)
}

// Checks that the server at the address answers and takes its password within the wait the window's settings give, asked through the
// proxy and with the authorities of the environment of the profile
func (s *State) Reach(ctx context.Context, profile, backend string) error {
	s.mu.Lock()
	wait := reachWait
	if s.wait != nil {
		wait = max(s.wait(), time.Second)
	}
	s.mu.Unlock()
	return reach(ctx, backend, s.config.In(profile).Getenv, wait)
}

// Whether the server at the address answers and takes its password, asked through the proxy and with the authorities of the environment
// of the profile of the settings
func (s *State) Answers(ctx context.Context, cfg *config.Config, backend string) error {
	return reach(ctx, backend, cfg.Getenv, reachWait)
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

// Server the windows of this computer on the profile run on, empty for each terminal's own; the window's profile when none is named
func (s *State) Backend(profile string) (string, error) {
	if profile == "" {
		profile = s.Profile()
	}
	if !s.config.Exists(profile) {
		return "", fmt.Errorf("There is no profile named %s. Your profiles are in /profiles.", profile)
	}
	return s.read(profile)
}

// Sets the server the windows of this computer on the profile run on, empty for each terminal's own; the window's profile when none is
// named. The window of this terminal connects again when it is on that profile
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
		return errors.New("Pick a profile first. The server address is saved with the profile.")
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
