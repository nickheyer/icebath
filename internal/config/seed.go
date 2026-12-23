package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// SeedRecord is the filename in the config directory tracking seeded container defaults.
const SeedRecord = "seeded.json"

// seedWait is the maximum time startup waits for another container process to finish seeding.
const seedWait = 30 * time.Second

// seedPhase is the startup watchdog lease phase for seeding defaults.
const seedPhase = "image_defaults"

// SigninVariable provides YAML or JSON provider credentials to bootstrap on container startup.
const SigninVariable = "ICEBATH_SIGNIN_BOOTSTRAP"

// Provider and account config keys.
const (
	providersKey = "providers"
	accountsKey  = "accounts"
)

// seeded records which image defaults have been applied.
type seeded struct {
	// Files maps slash-separated relative paths to seeding records.
	Files map[string]seededFile `json:"files"`
	// Signins stores the SHA-256 hex digest of the last applied SigninVariable payload.
	Signins string `json:"signins,omitempty"`
	// Marker records when a stale package-manager marker was removed.
	Marker time.Time `json:"marker,omitzero"`
}

// seededFile records a single seeded or preserved default file.
type seededFile struct {
	At     time.Time `json:"at"`
	Digest string    `json:"sha256,omitempty"`
	Kept   bool      `json:"kept,omitempty"`
}

// Seed copies container image defaults, bootstraps SigninVariable accounts, and removes stale package-manager markers under a file lock.
func (c *Config) Seed(defaults, profile string) {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		log.Warn().Err(err).Msg("Failed to create config directory for image defaults")
		return
	}
	// Extend the startup watchdog lease while waiting for a concurrent seed.
	c.lease(seedWait+time.Minute, seedPhase)
	unlock, err := fsx.Lock(context.Background(), filepath.Join(c.dir, SeedRecord+".lock"), seedWait)
	if err != nil {
		log.Warn().Err(err).Msg("Skipped image defaults because another process holds the seed lock")
		return
	}
	defer unlock()
	record := seeded{Files: map[string]seededFile{}}
	path := filepath.Join(c.dir, SeedRecord)
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &record) != nil {
			log.Warn().Str("path", path).Msg("Image defaults record is unreadable, so no further defaults are seeded")
			return
		}
		if record.Files == nil {
			record.Files = map[string]seededFile{}
		}
	}
	before, _ := json.Marshal(record)
	c.seedFiles(defaults, &record)
	if text := strings.TrimSpace(os.Getenv(SigninVariable)); text != "" {
		sum := sha256.Sum256([]byte(text))
		if digest := hex.EncodeToString(sum[:]); digest != record.Signins && c.seedSignins(text, profile) {
			record.Signins = digest
		}
	}
	if record.Marker.IsZero() && c.unmark() {
		record.Marker = time.Now()
	}
	if after, _ := json.Marshal(record); string(after) == string(before) {
		return
	}
	data, _ := json.MarshalIndent(record, "", "  ")
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Err(err).Msg("Failed to write image defaults record, so seeding runs again at the next start")
	}
}

// seedFiles copies untracked regular files from defaults into the config directory without overwriting existing files.
func (c *Config) seedFiles(defaults string, record *seeded) {
	if defaults == "" {
		return
	}
	filepath.WalkDir(defaults, func(source string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(defaults, source)
		if err != nil || !filepath.IsLocal(rel) {
			return nil
		}
		name := filepath.ToSlash(rel)
		if _, done := record.Files[name]; done {
			return nil
		}
		// Renew the startup watchdog lease for each copied file.
		c.lease(time.Minute, seedPhase)
		digest, err := place(source, filepath.Join(c.dir, rel), private(name))
		switch {
		case errors.Is(err, fs.ErrExist):
			record.Files[name] = seededFile{At: time.Now(), Kept: true}
			log.Info().Str("file", name).Msg("Skipped image default because target file already exists")
		case err != nil:
			log.Warn().Err(err).Str("file", name).Msg("Failed to copy image default")
		default:
			record.Files[name] = seededFile{At: time.Now(), Digest: digest}
			log.Info().Str("file", name).Msg("Copied image default into settings directory")
		}
		return nil
	})
}

// private reports whether a seeded file contains sensitive settings or credentials requiring 0600 permissions.
func private(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return base == ".env" || strings.HasSuffix(base, ".env") || base == "config.yaml"
}

// place writes source to target exclusively (failing with fs.ErrExist on existing files or symlinks) and returns its SHA-256 digest.
func place(source, target string, private bool) (string, error) {
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	mode := os.FileMode(0o644)
	if private {
		mode = 0o600
	}
	// O_EXCL fails if target exists, including dangling symlinks.
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, sum), in); err != nil {
		out.Close()
		os.Remove(target)
		return "", err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(target)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(target)
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// seedSignins imports missing providers and accounts from SigninVariable into profile.
func (c *Config) seedSignins(text, profile string) bool {
	var doc any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		log.Warn().Err(err).Msg(SigninVariable + " is not valid YAML or JSON; skipping sign-in bootstrap")
		return false
	}
	tree, _ := plain(doc).(map[string]any)
	if providers, ok := tree[providersKey].(map[string]any); ok {
		tree = providers
	}
	if len(tree) == 0 {
		log.Warn().Msg(SigninVariable + " contains no providers, so no sign-in is seeded")
		return false
	}
	into := c.In(profile)
	taken := true
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		value := tree[name]
		if !into.Holds(providersKey + "." + name) {
			if err := into.SetNamed(providersKey, value, name); err != nil {
				log.Warn().Err(err).Str("provider", name).Msg("Failed to add sign-in from " + SigninVariable)
				taken = false
				continue
			}
			log.Info().Str("provider", name).Msg("Added provider sign-ins from " + SigninVariable)
			continue
		}
		provider, _ := value.(map[string]any)
		accounts, _ := provider[accountsKey].(map[string]any)
		for _, account := range slices.Sorted(maps.Keys(accounts)) {
			if into.Holds(providersKey + "." + name + "." + accountsKey + "." + account) {
				continue
			}
			if err := into.SetNamed(providersKey, accounts[account], name, accountsKey, account); err != nil {
				log.Warn().Err(err).Str("provider", name).Str("account", account).Msg("Failed to add account sign-in from " + SigninVariable)
				taken = false
				continue
			}
			log.Info().Str("provider", name).Str("account", account).Msg("Added account sign-in from " + SigninVariable)
		}
	}
	return taken
}

// unmark removes stale .managed marker files from the config directory and profile directories in container images.
func (c *Config) unmark() bool {
	folders := []string{c.dir}
	if entries, err := os.ReadDir(filepath.Join(c.dir, profiles)); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && Named(entry.Name()) {
				folders = append(folders, filepath.Join(c.dir, profiles, entry.Name()))
			}
		}
	}
	clean := true
	for _, folder := range folders {
		marker := filepath.Join(folder, managedMarker)
		if !fsx.Lexists(marker) {
			continue
		}
		if err := os.Remove(marker); err != nil {
			log.Warn().Err(err).Str("path", marker).Msg("Failed to remove stale package manager marker, so settings remain locked")
			clean = false
			continue
		}
		log.Info().Str("path", marker).Msg("Removed stale package manager marker")
	}
	return clean
}
