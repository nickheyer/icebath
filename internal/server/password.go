package server

import (
	"errors"
	"maps"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

// Varied is how many different characters a server password needs at least, so it is not easy to guess.
const Varied = 6

// Weak reports whether password is easy to guess: shorter than serverconfig.APIKeyLength characters, or made of fewer than Varied
// different characters.
func Weak(password string) bool {
	if utf8.RuneCountInString(password) < serverconfig.APIKeyLength {
		return true
	}
	seen := map[rune]bool{}
	for _, r := range password {
		seen[r] = true
	}
	return len(seen) < Varied
}

// SavePassword saves password as the server password the way a secret setting is saved: in every profile's keys file, with a reference
// to it in the shared settings, so a settings file, a backup without keys and a profile copy keep only the reference. When the reference
// cannot be written, the keys files are restored. It is refused while the server's environment gives the password
// (serverconfig.TokenVariable), which a saved password would not replace.
func SavePassword(cfg *config.Config, password string) error {
	before := map[string]map[string]string{}
	for _, profile := range cfg.Profiles() {
		before[profile] = maps.Clone(within(cfg, profile).Dotenv())
	}
	held, err := cfg.Hold(serverconfig.Token, password)
	if err != nil {
		return err
	}
	if held.Kept == nil {
		return nil
	}
	if err := cfg.Set(serverconfig.Token, held.Kept); err != nil {
		failed := []error{err}
		for _, profile := range held.Profiles {
			was, had := before[profile][held.Variable]
			failed = append(failed, within(cfg, profile).RestoreEnv(held.Variable, was, had))
		}
		return errors.Join(failed...)
	}
	return nil
}

// within returns cfg when it reads profile, and the settings of profile otherwise.
func within(cfg *config.Config, profile string) *config.Config {
	if profile == cfg.Profile() {
		return cfg
	}
	return cfg.In(profile)
}
