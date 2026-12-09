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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File of the settings folder recording what of the defaults of the container image went into it, each once
const SeedRecord = "seeded.json"

// Longest a start waits for another process of the container putting the defaults in
const seedWait = 30 * time.Second

// Phase of the startup watchdog's progress lease that the seed takes
const seedPhase = "image_defaults"

// Variable whose settings, YAML or JSON of the providers of a profile with their accounts and sign-ins, go into the profile as the container
// starts, so it starts signed in without a sign-in typed into it
const SigninVariable = "ICEBATH_SIGNIN_BOOTSTRAP"

// Keys of the providers of a profile and of the accounts of one, as the provider host keeps them
const (
	providersKey = "providers"
	accountsKey  = "accounts"
)

// What of the defaults went into the settings folder, and when
type seeded struct {
	// Files of the folder of defaults by their path below it, slash separated: each put in, or found there already and left
	Files map[string]seededFile `json:"files"`
	// Digest of the text of SigninVariable whose sign-ins went in, so the same ones never go in twice and others do
	Signins string `json:"signins,omitempty"`
	// When a stale marker of a package manager was removed
	Marker time.Time `json:"marker,omitzero"`
}

// One file of the defaults as the first start found it: put in with the digest of what was written, or left as a file a person had there
type seededFile struct {
	At     time.Time `json:"at"`
	Digest string    `json:"sha256,omitempty"`
	Kept   bool      `json:"kept,omitempty"`
}

// Puts the defaults of the container image into the settings folder, as the account the process became, under the lock of its record: every
// file of the folder of defaults at the same path below the settings folder, once, made where nothing is there and never over a file or a
// link a person put there. The providers and accounts of SigninVariable into the profile named, those it has none of, once for each text
// the variable holds. And a marker of a package manager left in the settings folder or a profile's folder, which no package manager keeps
// the program of an image under and which would lock every setting, removed once. What it does and what fails is said in the log. A step
// that failed is tried again at the next start
func (c *Config) Seed(defaults, profile string) {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		log.Warn().Err(err).Msg("The image defaults could not be copied into the settings folder")
		return
	}
	// The startup watchdog waits out another process's seed and the copy of the defaults
	c.lease(seedWait+time.Minute, seedPhase)
	unlock, err := fsx.Lock(context.Background(), filepath.Join(c.dir, SeedRecord+".lock"), seedWait)
	if err != nil {
		log.Warn().Err(err).Msg("The image defaults could not be copied into the settings folder because another process held the lock")
		return
	}
	defer unlock()
	record := seeded{Files: map[string]seededFile{}}
	path := filepath.Join(c.dir, SeedRecord)
	if data, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(data, &record) != nil {
			log.Warn().Str("path", path).Msg("The image defaults record is unreadable, so no defaults are copied again")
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
		log.Warn().Err(err).Msg("The image defaults record could not be written, so the defaults are retried at the next start")
	}
}

// Puts each regular file of the folder of defaults the record names none of into the settings folder, recording it put in or kept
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
		// Each file copied renews the startup watchdog's lease, so a large set of defaults that copies on keeps it
		c.lease(time.Minute, seedPhase)
		digest, err := place(source, filepath.Join(c.dir, rel), private(name))
		switch {
		case errors.Is(err, fs.ErrExist):
			record.Files[name] = seededFile{At: time.Now(), Kept: true}
			log.Info().Str("file", name).Msg("An image default was skipped because the settings folder already has that file")
		case err != nil:
			log.Warn().Err(err).Str("file", name).Msg("An image default could not be copied into the settings folder")
		default:
			record.Files[name] = seededFile{At: time.Now(), Digest: digest}
			log.Info().Str("file", name).Msg("An image default was copied into the settings folder")
		}
		return nil
	})
}

// Whether a file of the defaults holds keys or settings, which only its owner may read
func private(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return base == ".env" || strings.HasSuffix(base, ".env") || base == "config.yaml"
}

// Copies the file to the path, made there only where nothing is, a link included, its folders made as needed: 0600 for a private one,
// otherwise 0644; the sha256 of what it wrote. fs.ErrExist when something was there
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
	// O_EXCL fails on a link whatever it names, as on any other file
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

// Writes the providers of the text into the profile, each it has none of, and of each it has, the accounts it has none of: the text is YAML
// or JSON of the providers, or of settings whose providers are taken. Whether every one of them is in the profile now
func (c *Config) seedSignins(text, profile string) bool {
	var doc any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		log.Warn().Err(err).Msg(SigninVariable + " holds neither YAML nor JSON, so no sign-in went into the profile")
		return false
	}
	tree, _ := plain(doc).(map[string]any)
	if providers, ok := tree[providersKey].(map[string]any); ok {
		tree = providers
	}
	if len(tree) == 0 {
		log.Warn().Msg(SigninVariable + " has no providers, so no sign-in was added to the profile")
		return false
	}
	into := c.In(profile)
	taken := true
	for _, name := range slices.Sorted(maps.Keys(tree)) {
		value := tree[name]
		if !into.Holds(providersKey + "." + name) {
			if err := into.SetNamed(providersKey, value, name); err != nil {
				log.Warn().Err(err).Str("provider", name).Msg("A sign-in from " + SigninVariable + " could not be added to the profile")
				taken = false
				continue
			}
			log.Info().Str("provider", name).Msg("A provider's sign-ins were added to the profile from " + SigninVariable)
			continue
		}
		provider, _ := value.(map[string]any)
		accounts, _ := provider[accountsKey].(map[string]any)
		for _, account := range slices.Sorted(maps.Keys(accounts)) {
			if into.Holds(providersKey + "." + name + "." + accountsKey + "." + account) {
				continue
			}
			if err := into.SetNamed(providersKey, accounts[account], name, accountsKey, account); err != nil {
				log.Warn().Err(err).Str("provider", name).Str("account", account).Msg("A sign-in from " + SigninVariable + " could not be added to " +
					"the profile")
				taken = false
				continue
			}
			log.Info().Str("provider", name).Str("account", account).Msg("A sign-in went into the profile from " + SigninVariable)
		}
	}
	return taken
}

// Removes the marker of a package manager from the settings folder and from the folder of each profile: the program of an image is the
// image's, so a marker another install left there is stale, and would keep every setting from changing. Whether none is left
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
			log.Warn().Err(err).Str("path", marker).Msg("A stale package manager marker could not be removed, so every setting stays locked")
			clean = false
			continue
		}
		log.Info().Str("path", marker).Msg("A package manager marker was removed because the image owns its program")
	}
	return clean
}
