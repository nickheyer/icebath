package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// States of a place, in the words every page and command says them in
const (
	Ready      = "Ready"
	NeedsSetup = "Needs setup"
	CantRun    = "Can't run"
)

// How a place stands for a profile
type Place struct {
	Backend Backend
	// The profile's commands run there
	Selected bool
	// Ready, Needs setup or Can't run
	State string
	// This computer lacks what the place needs, such as its program, so nothing on its page makes it run
	Missing bool
	// What keeps it from running, a sentence. Empty while it is ready
	Why    string
	Checks []Check
}

// Every place as the profile sees it from the folder a window works in, in the order they were registered, all looked at side by side as
// the page of the places reads them: a slow probe takes an answer a few seconds old where one is kept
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

// How the place stands for the profile: Can't run while this computer lacks what it needs, Needs setup while a setting or a check keeps it
// from running, otherwise Ready; why, and what was checked, such as the project the folder a window works in links, empty for none. Recent
// lets a slow probe take an answer a few seconds old, as the page's own reads do. A user's own act asks for real
func (t *Terminal) Place(cfg *config.Config, backend Backend, dir string, recent bool) Place {
	place := Place{Backend: backend, Selected: backend.Name == t.Chosen(cfg), State: Ready}
	// A setting that holds a value it can't take keeps the place from being ready, and its refusal says why
	err := unusable(cfg, backend)
	switch {
	case err != nil:
	case backend.Doctor != nil:
		place.Checks, err = backend.Doctor(cfg, dir, recent)
	case backend.Check != nil:
		err = backend.Check(cfg)
	}
	// A failed check keeps the place from being ready whether or not it says more than its state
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

// Name of the place the profile's commands run on: what an environment variable names over the settings, otherwise the settings
func (t *Terminal) Chosen(cfg *config.Config) string {
	return strings.ToLower(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)))
}

// Environment variable that names the place over the settings, empty when none does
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

// Runs the profile's commands on the place of the name from the next one on, answering what changed. Held when an environment variable
// names another place, which the commands still run on
func (t *Terminal) Use(cfg *config.Config, name, dir string) (string, bool, error) {
	backend, ok := t.Named(cfg, name)
	if !ok {
		return "", false, fmt.Errorf("icebath has no place to run commands named %q. The places are %s.", name, t.titles(cfg))
	}
	if err := cfg.Set(terminalconfig.Backend, backend.Name); err != nil {
		return "", false, err
	}
	if variable := t.Holder(cfg); variable != "" && t.Chosen(cfg) != backend.Name {
		named := t.Chosen(cfg)
		if other, ok := t.Named(cfg, named); ok {
			named = other.Title
		}
		return backend.Title + " is chosen, but " + variable + " names " + named + ", which wins while it is set.", true, nil
	}
	if place := t.Place(cfg, backend, dir, false); place.State != Ready {
		return backend.Title + " now runs the agent's commands, but it can't run yet.", false, nil
	}
	return backend.Title + " now runs the agent's commands.", false, nil
}

// Readies the backend of the name for the profile ahead of its first command, saying how it goes line by line. Dir is the folder the
// window or command that asked works in
func (t *Terminal) Prepare(ctx context.Context, cfg *config.Config, name, dir string, say func(line string)) error {
	backend, ok := t.Named(cfg, name)
	if !ok {
		return fmt.Errorf("icebath has no place to run commands named %q. The places are %s.", name, t.titles(cfg))
	}
	// An image or target the settings can't take is refused before anything is built for its default
	if err := unusable(cfg, backend); err != nil {
		return err
	}
	if backend.Prepare == nil {
		say(backend.Title + " needs nothing set up first. Commands run there as soon as you choose it.")
		return nil
	}
	return backend.Prepare(ctx, cfg, dir, say)
}
