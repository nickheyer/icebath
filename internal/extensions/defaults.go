package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/power"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// File of the extensions folder naming the default extensions the profile was given once, so one removed or turned off stays the user's
// choice
const givenFile = ".defaults.json"

// Looks after the profile in the background from the first time it is seen: its default extensions installed, then its extensions started
// so the secret stores, voices, recognizers and wake engines they bring are there before anything asks. The defaults are fetched with
// nobody asking, so while On battery holds downloads the extensions it has start first and the defaults come once it lets them
func (h *Extensions) attend(profile string) {
	if profile == "" || h.ctx.Err() != nil {
		return
	}
	h.mu.Lock()
	seen := h.attended[profile]
	h.attended[profile] = true
	h.mu.Unlock()
	if seen {
		return
	}
	cfg := h.Config(profile)
	h.Go(func() {
		// The update loop looks after the profile's extensions from now on
		waits := h.defaults(h.ctx, cfg)
		h.rouse()
		if h.looksAfter(profile) {
			h.Guests(cfg)
		}
		if waits && power.Wait(h.ctx, cfg, power.Downloads, "The default extension download for "+profile) == nil && h.looksAfter(profile) {
			h.defaults(h.ctx, cfg)
			h.rouse()
			h.Guests(cfg)
		}
	})
}

// Profiles the host looks after, by name
func (h *Extensions) attending() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.attended))
}

// Whether the host still looks after the profile, which it stops doing before the profile's folder moves or goes
func (h *Extensions) looksAfter(profile string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attended[profile]
}

// Installs every default extension of the catalog the profile never had, fetched from its repository while the profile lets features
// download what they need. One that fails is tried again the next time the profile is looked after. Whether those left wait for the
// computer to be plugged in, as On battery says of what is fetched with nobody asking
func (h *Extensions) defaults(ctx context.Context, cfg *config.Config) (waits bool) {
	if Safe(cfg) || !h.packages.LazyAllowed(cfg) {
		return false
	}
	defer h.working(cfg.Profile())()
	given := readGiven(cfg)
	entries, _, _ := h.Offered(ctx, cfg, false)
	changed := false
	for _, entry := range entries {
		if ctx.Err() != nil || !h.looksAfter(cfg.Profile()) {
			break
		}
		if !entry.Default || !slices.Contains(defaultTiers, entry.Tier) || !entry.Runs() || slices.Contains(given, entry.Name) {
			continue
		}
		changed = true
		if _, ok := h.Extension(cfg, entry.Name); ok {
			given = append(given, entry.Name)
			continue
		}
		if power.Holds(cfg, power.Downloads) != "" {
			waits = true
			break
		}
		review, err := h.Inspect(ctx, cfg, entry.Name, "")
		if err == nil && (review.Dangerous || review.Builds) {
			h.Cancel(cfg, review.Token)
			err = errors.New("the scan found something dangerous, or it builds from source")
		}
		if err == nil {
			_, err = h.Install(ctx, cfg, review.Token, nil, false)
		}
		if err != nil {
			log.Warn().Str("extension", entry.Name).Str("profile", cfg.Profile()).Err(err).Msg("A default extension was not installed")
			continue
		}
		log.Info().Str("extension", entry.Name).Str("profile", cfg.Profile()).Msg("A default extension was installed")
		given = append(given, entry.Name)
	}
	if !changed || !h.looksAfter(cfg.Profile()) {
		return waits
	}
	if err := writeGiven(cfg, given); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("The record of default extensions was not written")
	}
	return waits
}

func readGiven(cfg *config.Config) []string {
	var names []string
	if data, err := os.ReadFile(filepath.Join(Folder(cfg), givenFile)); err == nil {
		json.Unmarshal(data, &names)
	}
	return names
}

func writeGiven(cfg *config.Config, names []string) error {
	slices.Sort(names)
	data, err := json.Marshal(slices.Compact(names))
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(Folder(cfg), givenFile), append(data, '\n'), 0o644)
}

// Looks after a profile just made, its default extensions installed behind the making so it is not held up by a download. One cloned with
// every file keeps the extensions it was copied with
func (h *Extensions) Seed(making profile.Making) ([]string, error) {
	h.attend(making.Profile)
	return nil, nil
}

// Starts looking after a profile once a window here is on it or a session of it runs here
func (h *Extensions) Use(name string) error {
	h.attend(name)
	return nil
}
