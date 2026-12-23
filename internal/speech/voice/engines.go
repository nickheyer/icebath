package voice

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// steps passes the progress of a package install on as install steps.
type steps func(text string)

func (s steps) Line(text string, _ packages.Tone) { s(text) }

func (s steps) Status(text string) { s(text) }

func (steps) Live() bool { return false }

// engine resolves the wake-word engine name names, or the one cfg's wake word uses when name is empty.
func engine(sp *speech.Speech, cfg *config.Config, name string) (speech.Engine, error) {
	if strings.TrimSpace(name) == "" {
		name = cfg.GetString(speechconfig.WakeProvider)
	}
	e, ok := sp.WakeEngine(cfg, name, sp.WakeModel(cfg, nil))
	if !ok {
		return speech.Engine{}, errors.New("No wake word engine is called " + strings.TrimSpace(name) + ". Pick one with /wake provider <engine>.")
	}
	return e, nil
}

// InstallEngine installs what a wake-word engine needs on this computer, the one name names or else the one cfg's wake word uses,
// telling each step to say: its Python package set, then its model download. It returns the engine installed.
func InstallEngine(ctx context.Context, sp *speech.Speech, profiles *profile.Profiles, cfg *config.Config, name string,
	say func(step string)) (speech.Engine, error) {
	e, err := engine(sp, cfg, name)
	if err != nil {
		return e, err
	}
	if e.Supported != nil && !e.Supported(sp) {
		return e, errors.New(e.Title + " has no build for this computer. Pick another engine with /wake provider <engine>.")
	}
	if e.Extra != "" {
		say("Installing " + sp.Packages().ExtraTitle(e.Extra) + " for " + e.Title + ".")
		if _, err := sp.Packages().ProvisionExtra(ctx, cfg, e.Extra, steps(say)); err != nil {
			return e, err
		}
	}
	if e.Fetch != nil {
		if err := e.Fetch(ctx, WakeFor(sp, Settings(ctx, sp, profiles, cfg, true)), say); err != nil {
			return e, err
		}
	}
	say(e.Title + " is installed.")
	return e, nil
}

// SaveKey saves value as the access key of the wake-word engine cfg's wake word uses, in the profile's .env file of the computer that
// listens, and returns the engine.
func SaveKey(sp *speech.Speech, cfg *config.Config, value string) (speech.Engine, error) {
	e, err := engine(sp, cfg, "")
	if err != nil {
		return e, err
	}
	value = strings.TrimSpace(value)
	switch {
	case e.KeyEnv == "":
		return e, errors.New(e.Title + " needs no access key.")
	case value == "":
		return e, errors.New("Give the access key, as in /wake key <key>.")
	}
	if locked := cfg.EnvLock(e.KeyEnv); locked != nil {
		return e, locked
	}
	if err := cfg.EnvWritable(e.KeyEnv); err != nil {
		return e, err
	}
	return e, cfg.SaveEnv(e.KeyEnv, value)
}
