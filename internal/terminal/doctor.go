package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Backend status labels used across pages and commands.
const (
	Ready      = "Ready"
	NeedsSetup = "Needs setup"
	CantRun    = "Can't run"
)

// Place summarizes a backend's configuration and readiness for a profile.
type Place struct {
	Backend Backend
	// Selected is true if the profile currently uses this backend.
	Selected bool
	// Ready, Needs setup, or Can't run.
	State string
	// Missing is true if a required local dependency is absent and cannot be fixed via settings.
	Missing bool
	// Why explains why the backend is not ready; empty when Ready.
	Why    string
	Checks []Check
}

// Places inspects all registered backends concurrently from dir, allowing cached probe results for fast UI rendering.
func (t *Terminal) Places(cfg *config.Config, dir string) []Place {
	backends := t.Of(cfg)
	places := make([]Place, len(backends))
	var looks sync.WaitGroup
	for i, backend := range backends {
		looks.Go(func() { places[i] = t.Place(cfg, backend, dir, true) })
	}
	looks.Wait()
	return places
}

// Place evaluates backend readiness for cfg from dir; when recent is true, slow probes may return cached results.
func (t *Terminal) Place(cfg *config.Config, backend Backend, dir string, recent bool) Place {
	place := Place{Backend: backend, Selected: backend.Name == t.Chosen(cfg), State: Ready}
	// Reject invalid settings before probing the backend.
	err := unusable(cfg, backend)
	switch {
	case err != nil:
	case backend.Doctor != nil:
		place.Checks, err = backend.Doctor(cfg, dir, recent)
	case backend.Check != nil:
		err = backend.Check(cfg)
	}
	// Any failed check prevents the backend from being Ready.
	failed := false
	for _, check := range place.Checks {
		if check.OK {
			continue
		}
		if !failed {
			place.Why = check.Detail
		}
		failed = true
	}
	switch _, missing := errors.AsType[*MissingError](err); {
	case missing:
		place.State, place.Missing = CantRun, true
	case err != nil || failed:
		place.State = NeedsSetup
	}
	if place.Why == "" && err != nil {
		place.Why = err.Error()
	}
	if place.Why == "" && failed {
		for _, check := range place.Checks {
			if !check.OK {
				place.Why = cmp.Or(check.Fix, check.Label+": "+check.State)
				break
			}
		}
	}
	return place
}

// Chosen returns the configured backend name for cfg, normalized to lowercase.
func (t *Terminal) Chosen(cfg *config.Config) string {
	return strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
}

// Holder returns the environment variable overriding terminal.backend, or empty if unset.
func (t *Terminal) Holder(cfg *config.Config) string {
	_, setting, ok := cfg.Setting(terminalconfig.Backend)
	if !ok {
		return ""
	}
	if source, variable := cfg.Source(setting); source == config.FromEnvironment {
		return variable
	}
	return ""
}

// Use switches the profile's backend to name and returns a status message and whether an env var overrides it.
func (t *Terminal) Use(cfg *config.Config, name, dir string) (string, bool, error) {
	backend, ok := t.Named(cfg, name)
	if !ok {
		return "", false, fmt.Errorf("unknown terminal backend %q; available: %s", name, t.titles(cfg))
	}
	if err := cfg.Set(terminalconfig.Backend, backend.Name); err != nil {
		return "", false, err
	}
	if variable := t.Holder(cfg); variable != "" && t.Chosen(cfg) != backend.Name {
		named := t.Chosen(cfg)
		if other, ok := t.Named(cfg, named); ok {
			named = other.Title
		}
		return backend.Title + " is configured, but " + variable + " overrides it with " + named + " while set.", true, nil
	}
	if place := t.Place(cfg, backend, dir, false); place.State != Ready {
		return backend.Title + " is now selected, though it is not ready to run commands yet.", false, nil
	}
	return backend.Title + " is now active for agent commands.", false, nil
}

// Prepare runs setup for the named backend in dir and streams status lines to say.
func (t *Terminal) Prepare(ctx context.Context, cfg *config.Config, name, dir string, say func(line string)) error {
	backend, ok := t.Named(cfg, name)
	if !ok {
		return fmt.Errorf("unknown terminal backend %q; available: %s", name, t.titles(cfg))
	}
	// Reject invalid image or target settings before running setup.
	if err := unusable(cfg, backend); err != nil {
		return err
	}
	if backend.Prepare == nil {
		say(backend.Title + " requires no setup and is ready to use immediately.")
		return nil
	}
	return backend.Prepare(ctx, cfg, dir, say)
}
