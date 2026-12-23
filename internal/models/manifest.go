package models

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// manifestDeadline caps a single model catalog fetch.
	manifestDeadline = 8 * time.Second
	// manifestRetry is how long a failed catalog address waits before it is asked again; a cached copy is served meanwhile.
	manifestRetry = 5 * time.Minute
	// manifestIdle is how long an absent or offline catalog read is remembered before the disk cache is read again.
	manifestIdle = time.Minute
)

// manifest is a parsed model catalog: per provider, the models it recommends in order.
type manifest struct {
	providers map[string][]curated
}

// curated is one model a catalog lists for a provider.
type curated struct {
	id    string
	about string
	// lead marks the model the provider is used with when no model was picked.
	lead bool
}

// manifestJSON is the model catalog wire format. Pointers distinguish missing fields, which make the catalog invalid.
type manifestJSON struct {
	Version   *int `json:"version"`
	Providers *map[string]struct {
		Models *[]struct {
			ID          *string `json:"id"`
			Description string  `json:"description"`
			Default     bool    `json:"default"`
		} `json:"models"`
	} `json:"providers"`
}

// parseManifest validates and parses a model catalog. A catalog from a newer schema version is refused rather than guessed at.
func parseManifest(raw []byte) (*manifest, error) {
	var wire manifestJSON
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &wire); err != nil {
		return nil, fmt.Errorf("The model catalog is not valid JSON: %w", err)
	}
	switch {
	case wire.Version == nil:
		return nil, errors.New("The model catalog has no version.")
	case *wire.Version > modelsconfig.CatalogVersion:
		return nil, fmt.Errorf("The model catalog uses schema version %d, and this icebath reads version %d or older.", *wire.Version,
			modelsconfig.CatalogVersion)
	case wire.Providers == nil:
		return nil, errors.New("The model catalog has no providers.")
	}
	out := &manifest{providers: make(map[string][]curated, len(*wire.Providers))}
	for name, block := range *wire.Providers {
		if block.Models == nil {
			return nil, fmt.Errorf("The model catalog entry for %s has no models list.", name)
		}
		rows := make([]curated, 0, len(*block.Models))
		for _, entry := range *block.Models {
			if entry.ID == nil || strings.TrimSpace(*entry.ID) == "" {
				return nil, fmt.Errorf("The model catalog entry for %s lists a model without an ID.", name)
			}
			rows = append(rows, curated{id: strings.TrimSpace(*entry.ID), about: strings.TrimSpace(entry.Description), lead: entry.Default})
		}
		out.providers[strings.ToLower(strings.TrimSpace(name))] = rows
	}
	return out, nil
}

// manifestRead is a catalog held in memory with the time its copy was fetched.
type manifestRead struct {
	data    *manifest
	fetched time.Time
}

// manifestURLs returns the catalog addresses that apply to route: the provider's own address first, then the profile's.
func (m *Models) manifestURLs(cfg *config.Config, route provider.Route) []string {
	var out []string
	if instance, ok := m.providers.Instance(cfg, route.Provider); ok {
		if own := strings.TrimSpace(instance.Settings.GetString(providerconfig.CatalogURL)); own != "" {
			out = append(out, own)
		}
	}
	if shared := strings.TrimSpace(cfg.GetString(modelsconfig.CatalogURL)); shared != "" && !slices.Contains(out, shared) {
		out = append(out, shared)
	}
	return out
}

// curatedFor returns the models the first applicable catalog lists for route's provider, matched by provider ID, kind, or kind alias.
// With network false only cached catalogs are read. With refresh true every address is fetched again, past any failure backoff.
func (m *Models) curatedFor(ctx context.Context, cfg *config.Config, route provider.Route, network, refresh bool) []curated {
	urls := m.manifestURLs(cfg, route)
	if len(urls) == 0 {
		return nil
	}
	names := []string{strings.ToLower(route.Provider), strings.ToLower(route.Spec)}
	if spec, ok := m.providers.Spec(route.Spec); ok {
		names = append(names, strings.ToLower(spec.Name))
		for _, alias := range spec.Aliases {
			names = append(names, strings.ToLower(alias))
		}
	}
	for _, target := range urls {
		held := m.manifest(ctx, cfg, target, network, refresh)
		if held == nil {
			continue
		}
		for _, name := range names {
			if rows, ok := held.providers[name]; ok && name != "" {
				return rows
			}
		}
	}
	return nil
}

// manifest returns the catalog at target from memory, the profile's disk cache, or the network. An expired copy is served while a
// background fetch replaces it, and only a missing copy blocks on the network. A failed fetch keeps any cached copy and is not retried
// for manifestRetry unless refresh is true.
func (m *Models) manifest(ctx context.Context, cfg *config.Config, target string, network, refresh bool) *manifest {
	s := m.of(cfg)
	network = network && !IsOffline(ctx)
	kept := cfg.GetDuration(modelsconfig.KeptFor)
	if refresh {
		s.mu.Lock()
		delete(s.manifestRetry, target)
		s.mu.Unlock()
	}
	read := s.manifests.Get(ctx, target, refresh, func(ctx context.Context) (manifestRead, time.Duration) {
		disk := s.manifestDisk(target)
		fresh := disk.data != nil && time.Since(disk.fetched) < kept
		switch {
		case fresh && !refresh:
			return disk, kept - time.Since(disk.fetched)
		case !network:
			return disk, manifestIdle
		case disk.data != nil && !refresh:
			s.background("catalog:"+target, func() {
				if fetched, ok := m.fetchManifest(context.Background(), cfg, s, target); ok {
					s.manifests.Keep(target, fetched, kept)
				}
			})
			return disk, manifestIdle
		case !refresh && s.backingOff(target):
			return disk, manifestIdle
		}
		if fetched, ok := m.fetchManifest(ctx, cfg, s, target); ok {
			return fetched, kept
		}
		return disk, manifestIdle
	})
	return read.data
}

// manifestDisk reads the profile's cached copy of the catalog at target, or an empty read when none is valid.
func (s *state) manifestDisk(target string) manifestRead {
	path := s.file(manifestCache(target))
	info, err := os.Stat(path)
	if err != nil {
		return manifestRead{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return manifestRead{}
	}
	data, err := parseManifest(raw)
	if err != nil {
		log.Debug().Err(err).Str("file", path).Msg("Ignored an invalid cached model catalog")
		return manifestRead{}
	}
	return manifestRead{data: data, fetched: info.ModTime()}
}

// manifestCache names the profile cache file holding the catalog fetched from target.
func manifestCache(target string) string {
	return "model_catalog_" + fingerprint(target) + ".json"
}

// backingOff reports whether a recent fetch of target failed and its retry delay has not passed.
func (s *state) backingOff(target string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Now().Before(s.manifestRetry[target])
}

// fetchManifest downloads and validates the catalog at target, saving it to the profile cache. A failure starts the retry delay.
func (m *Models) fetchManifest(ctx context.Context, cfg *config.Config, s *state, target string) (manifestRead, bool) {
	ctx, cancel := context.WithTimeout(ctx, manifestDeadline)
	defer cancel()
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath")}
	reply, err := send(ctx, cfg.Getenv, http.MethodGet, target, headers, nil, manifestDeadline, true)
	var data *manifest
	switch {
	case err != nil:
	case !reply.ok():
		err = &StatusError{Status: reply.status, URL: target, Body: reply.body}
	default:
		data, err = parseManifest(reply.body)
	}
	s.mu.Lock()
	if err != nil {
		s.manifestRetry[target] = time.Now().Add(manifestRetry)
	} else {
		delete(s.manifestRetry, target)
	}
	s.mu.Unlock()
	if err != nil {
		log.Info().Err(err).Str("url", target).Msgf("Failed to fetch the model catalog; it is not asked again for %s", manifestRetry)
		return manifestRead{}, false
	}
	if err := fsx.Write(s.file(manifestCache(target)), reply.body, 0o600); err != nil {
		log.Debug().Err(err).Str("url", target).Msg("Failed to save the model catalog cache")
	}
	return manifestRead{data: data, fetched: time.Now()}, true
}

// RefreshCatalogs fetches every model catalog that applies to the profile's providers again, past any failure backoff, so the next model
// list reads current recommendations. It returns the first fetch failure.
func (m *Models) RefreshCatalogs(ctx context.Context, cfg *config.Config) error {
	var urls []string
	for _, instance := range m.providers.Instances(cfg) {
		for _, target := range m.manifestURLs(cfg, provider.Route{Provider: instance.ID}) {
			if !slices.Contains(urls, target) {
				urls = append(urls, target)
			}
		}
	}
	if shared := strings.TrimSpace(cfg.GetString(modelsconfig.CatalogURL)); shared != "" && !slices.Contains(urls, shared) {
		urls = append(urls, shared)
	}
	s := m.of(cfg)
	var failed error
	for _, target := range urls {
		if m.manifest(ctx, cfg, target, true, true) == nil && failed == nil {
			failed = fmt.Errorf("The model catalog at %s could not be fetched or is not a valid catalog.", target)
		}
		if failed == nil && s.backingOff(target) {
			failed = fmt.Errorf("The model catalog at %s could not be fetched; the cached copy is used.", target)
		}
	}
	return failed
}

// curate applies the catalog's recommendations to listed rows: catalog models come first in catalog order, followed by the other listed
// models in provider order. The catalog's description fills a missing one, its default marks the model new sessions land on, and catalog
// order ranks rows the provider leaves unranked. Catalog models are matched by ID, ignoring case,
// or by the canonical ID the provider lists, so a model listed under an alias is not shown twice. When the provider listed no models,
// the catalog's own models stand in for them.
func curate(rows []provider.Facts, picks []curated, stood bool) []provider.Facts {
	if len(picks) == 0 {
		return rows
	}
	if stood && len(rows) == 0 {
		out := make([]provider.Facts, len(picks))
		for i, pick := range picks {
			out[i] = provider.Facts{ID: pick.id, About: pick.about, Default: pick.lead, Rank: i + 1}
		}
		return out
	}
	out := make([]provider.Facts, 0, len(rows))
	used := make([]bool, len(rows))
	for i, pick := range picks {
		at := slices.IndexFunc(rows, func(row provider.Facts) bool {
			return strings.EqualFold(row.ID, pick.id) || row.Canonical != "" && strings.EqualFold(row.Canonical, pick.id)
		})
		if at < 0 || used[at] {
			continue
		}
		used[at] = true
		row := rows[at]
		row.About = cmp.Or(row.About, pick.about)
		row.Default = row.Default || pick.lead
		if row.Rank == 0 {
			row.Rank = i + 1
		}
		out = append(out, row)
	}
	for i, row := range rows {
		if !used[i] {
			out = append(out, row)
		}
	}
	return out
}
