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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/power"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// givenFile records default extensions already provisioned for the profile so user removals or disables stick.
const givenFile = ".defaults.json"

// attend provisions default extensions and starts active extensions for profile in the background.
// When battery policy defers background downloads, existing extensions start first and defaults wait for AC power.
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
		// The background update loop handles this profile afterward.
		waits := h.defaults(h.ctx, cfg)
		h.rouse()
		if h.looksAfter(profile) {
			h.Guests(cfg)
		}
		if waits && power.Wait(h.ctx, cfg, power.Downloads, "Default extension download for "+profile) == nil && h.looksAfter(profile) {
			h.defaults(h.ctx, cfg)
			h.rouse()
			h.Guests(cfg)
		}
	})
}

// attending returns the names of profiles currently managed by the host.
func (h *Extensions) attending() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.attended))
}

// looksAfter reports whether the host is still managing profile.
func (h *Extensions) looksAfter(profile string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attended[profile]
}

// defaults installs any catalog default extensions not yet provisioned for cfg.
// Returns true if downloads were deferred while waiting for AC power.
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
			err = errors.New("security scan flagged dangerous content or requires building from source")
		}
		if err == nil {
			_, err = h.Install(ctx, cfg, review.Token, nil, false)
		}
		if err != nil {
			log.Warn().Str("extension", entry.Name).Str("profile", cfg.Profile()).Err(err).Msg("Failed to install default extension")
			continue
		}
		log.Info().Str("extension", entry.Name).Str("profile", cfg.Profile()).Msg("Installed default extension")
		given = append(given, entry.Name)
	}
	if !changed || !h.looksAfter(cfg.Profile()) {
		return waits
	}
	if err := writeGiven(cfg, given); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Failed to save default extensions record")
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

// Seed provisions default extensions asynchronously after a new profile is created.
func (h *Extensions) Seed(_ context.Context, making profile.Making) ([]string, error) {
	h.attend(making.Profile)
	return nil, nil
}

// Use starts managing a profile when a client or session switches to it. The work runs in the background under the host's context.
func (h *Extensions) Use(_ context.Context, name string) error {
	h.attend(name)
	return nil
}
