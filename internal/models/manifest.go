package models

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Online catalog as icebath ships it, what every read of it falls back to
//
//go:embed model-catalog.json
var shippedManifest []byte

const (
	manifestCache = "model_catalog.json"
	// Newest version of the catalog's shape this build reads
	manifestVersion = 1
	// Time an address that failed to answer is not asked again in this process, while nothing is kept on disk
	manifestRetry = 5 * time.Minute
	manifestWait  = 8 * time.Second
)

// One model of a provider's block of the online catalog
type ManifestModel struct {
	ID          string
	Description string
	// The model a route of the provider lands on when none is picked
	Default bool
}

// Catalog of the profile: a fresh copy kept on disk as it is, a stale one while a refresh runs in the background, otherwise fetched now,
// the shipped one when none of that works
func (m *Models) manifest(cfg *config.Config, refresh bool) map[string]any {
	s := m.of(cfg)
	if !cfg.GetBool(modelsconfig.CatalogEnabled) {
		// Nothing is fetched while it is off, so the copy on disk or the shipped one serves
		if kept, at := s.readManifest(); kept != nil {
			return s.holdManifest(kept, at)
		}
		return shipped()
	}
	// Asked at the address the setting comes to, and told of as it writes it
	address := strings.TrimSpace(cfg.GetString(modelsconfig.CatalogURL))
	shown := cmp.Or(strings.TrimSpace(cast.ToString(cfg.Written(modelsconfig.CatalogURL))), address)
	ttl := m.RefreshInterval(cfg)
	kept, at := s.readManifest()
	if !refresh && kept != nil {
		s.mu.Lock()
		held, heldAt := s.manifest, s.manifestAt
		s.mu.Unlock()
		if time.Since(at) < ttl && held != nil && heldAt.Equal(at) {
			return held
		}
		if time.Since(at) >= ttl {
			s.background("manifest", func() {
				if fetched := s.fetchManifest(cfg.Getenv, address, shown); fetched != nil {
					s.writeManifest(fetched)
				}
			})
		}
		return s.holdManifest(kept, at)
	}
	s.mu.Lock()
	waiting := time.Now().Before(s.manifestRetry[address])
	s.mu.Unlock()
	if !refresh && kept == nil && waiting {
		return shipped()
	}
	fetched := s.fetchManifest(cfg.Getenv, address, shown)
	s.mu.Lock()
	if fetched == nil {
		s.manifestRetry[address] = time.Now().Add(manifestRetry)
	} else {
		delete(s.manifestRetry, address)
	}
	s.mu.Unlock()
	if fetched != nil {
		s.writeManifest(fetched)
		if written, at := s.readManifest(); written != nil {
			return s.holdManifest(written, at)
		}
		return s.holdManifest(fetched, time.Now())
	}
	if kept != nil {
		return s.holdManifest(kept, at)
	}
	return shipped()
}

func (s *state) holdManifest(data map[string]any, at time.Time) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manifest, s.manifestAt = data, at
	return data
}

// Copy of the catalog on disk and when it was written, nil when missing or of a shape this build can't read. Decoded once for each version
// of the file, which its readers only read
func (s *state) readManifest() (map[string]any, time.Time) {
	path := s.file(manifestCache)
	data, at, ok := s.manifestFile.read(path, func() map[string]any {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		data, ok := decodeManifest(raw)
		if !ok {
			return nil
		}
		return data
	})
	if !ok || data == nil {
		return nil, time.Time{}
	}
	return data, at
}

func (s *state) writeManifest(data map[string]any) {
	err := writeJSON(s.file(manifestCache), data)
	s.manifestFile.forget()
	if err != nil {
		log.Info().Err(err).Msg("model catalog cache write failed")
	}
}

// Catalog at the address, otherwise at the mirror of the shipped one. nil when neither gives a valid one. Shown is the address as the
// settings write it, what the log says
func (s *state) fetchManifest(env httpx.Env, address, shown string) map[string]any {
	if data := s.getManifest(env, address, shown); data != nil {
		return data
	}
	if address != modelsconfig.MirrorCatalogURL {
		if data := s.getManifest(env, modelsconfig.MirrorCatalogURL, modelsconfig.MirrorCatalogURL); data != nil {
			log.Info().Str("url", modelsconfig.MirrorCatalogURL).Msg("model catalog primary URL failed, using fallback")
			return data
		}
	}
	return nil
}

// Catalog one address gives, asked through the network settings of the profile's environment. nil when it doesn't answer with a valid one.
// The log says the address as shown, which is how the settings write it, never the address a reference in it comes to
func (s *state) getManifest(env httpx.Env, target, shown string) map[string]any {
	data, err := askManifest(context.Background(), env, target, shown)
	if err != nil {
		log.Info().Str("url", shown).Err(err).Msg("model catalog fetch failed")
		return nil
	}
	return data
}

// Catalog one address gives, asked through the network settings of the environment. Why not when it doesn't answer with a catalog this
// build reads. The error names the address as shown, which is how the settings write it, never the address a reference in it comes to
func askManifest(ctx context.Context, env httpx.Env, target, shown string) (map[string]any, error) {
	reply, err := send(ctx, env, "GET", target, map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}, nil, manifestWait, true)
	if err != nil {
		if shown != target {
			err = httpx.Unaddressed(err)
		}
		return nil, err
	}
	if reply.status >= 400 {
		return nil, &StatusError{Status: reply.status, URL: shown}
	}
	data, ok := decodeManifest(reply.body)
	if !ok {
		return nil, fmt.Errorf("%s answered with no catalog of models this build reads", shown)
	}
	return data, nil
}

// An address the profile reads a catalog of models from
type CatalogSource struct {
	// Kind of provider whose own catalog it is, empty for the main catalog
	Provider string
	// Address asked, and the address as the settings write it, which is what a user is told
	Address, Shown string
	// The profile set the address rather than reading icebath's own
	Set bool
}

// Addresses the profile reads catalogs of models from: the main one, then the own catalog of each kind of provider by kind. None while the
// online catalog is turned off
func (m *Models) CatalogSources(cfg *config.Config) []CatalogSource {
	if !cfg.GetBool(modelsconfig.CatalogEnabled) {
		return nil
	}
	address := strings.TrimSpace(cfg.GetString(modelsconfig.CatalogURL))
	shown := strings.TrimSpace(cast.ToString(cfg.Written(modelsconfig.CatalogURL)))
	out := []CatalogSource{{Address: address, Shown: cmp.Or(shown, address), Set: address != modelsconfig.DefaultCatalogURL}}
	providers, _ := cfg.Get(modelsconfig.CatalogProviders).(map[string]any)
	written, _ := cfg.Written(modelsconfig.CatalogProviders).(map[string]any)
	for _, kind := range slices.Sorted(maps.Keys(providers)) {
		entry, _ := providers[kind].(map[string]any)
		target := strings.TrimSpace(text(entry["url"]))
		if target == "" {
			continue
		}
		writtenEntry, _ := written[kind].(map[string]any)
		out = append(out, CatalogSource{Provider: kind, Address: target, Shown: cmp.Or(strings.TrimSpace(text(writtenEntry["url"])), target),
			Set: true})
	}
	return out
}

// Why the catalog at the source can't be read, asked now through the profile's network settings and kept nowhere. nil when it answers
// with a catalog this build reads
func (m *Models) AskCatalog(ctx context.Context, cfg *config.Config, source CatalogSource) error {
	_, err := askManifest(ctx, cfg.Getenv, source.Address, source.Shown)
	return err
}

// Catalog as icebath ships it, the very file icebath.app publishes and the repository's mirror serves
func Shipped() []byte {
	return bytes.Clone(shippedManifest)
}

// Why a body is no catalog of models to publish, nil when it is one: what this build reads, every model listed once by its provider and
// at most one of them its default
func CheckCatalog(raw []byte) error {
	data, ok := decodeManifest(raw)
	if !ok {
		return fmt.Errorf("It is not a model catalog. A catalog needs a version of at most %d, and every model listed under a provider needs an id.",
			manifestVersion)
	}
	providers, _ := data["providers"].(map[string]any)
	for _, kind := range slices.Sorted(maps.Keys(providers)) {
		seen, defaults := map[string]bool{}, 0
		for _, model := range manifestModels(block(data, kind)) {
			if seen[model.ID] {
				return fmt.Errorf("The provider %s lists %s twice.", kind, model.ID)
			}
			seen[model.ID] = true
			if model.Default {
				defaults++
			}
		}
		if defaults > 1 {
			return fmt.Errorf("The provider %s has %d defaults, but a provider can have only a single default.", kind, defaults)
		}
	}
	return nil
}

// Catalog of a body when it has the shape: a version this build reads and providers whose models each have an id
func decodeManifest(raw []byte) (map[string]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	decoder.UseNumber()
	var data map[string]any
	if decoder.Decode(&data) != nil {
		return nil, false
	}
	version, ok := data["version"].(json.Number)
	if n, err := version.Int64(); !ok || err != nil || n > manifestVersion {
		return nil, false
	}
	providers, ok := data["providers"].(map[string]any)
	if !ok {
		return nil, false
	}
	for _, raw := range providers {
		block, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		models, ok := block["models"].([]any)
		if !ok {
			return nil, false
		}
		for _, item := range models {
			entry, ok := item.(map[string]any)
			if id, isText := entry["id"].(string); !ok || !isText || strings.TrimSpace(id) == "" {
				return nil, false
			}
		}
	}
	return data, true
}

// Catalog shipped with icebath, decoded once, as it never changes while icebath runs. Its readers only read it
var shipped = sync.OnceValue(func() map[string]any {
	data, ok := decodeManifest(shippedManifest)
	if !ok {
		panic("models: the shipped model catalog is not a valid catalog")
	}
	return data
})

func block(manifest map[string]any, kind string) map[string]any {
	providers, _ := manifest["providers"].(map[string]any)
	b, _ := providers[kind].(map[string]any)
	return b
}

// Models the online catalog lists for the kind, from the catalog its models.catalog.providers entry names first. nil when it lists none
func (m *Models) Manifest(cfg *config.Config, kind string, refresh bool) []ManifestModel {
	b := m.override(cfg, kind, refresh)
	if b == nil {
		b = block(m.manifest(cfg, refresh), kind)
	}
	return manifestModels(b)
}

func manifestModels(b map[string]any) []ManifestModel {
	items, _ := b["models"].([]any)
	var out []ManifestModel
	for _, item := range items {
		entry, _ := item.(map[string]any)
		id := strings.TrimSpace(text(entry["id"]))
		if id == "" {
			continue
		}
		on, _ := entry["default"].(bool)
		out = append(out, ManifestModel{ID: id, Description: text(entry["description"]), Default: on})
	}
	return out
}

// Address of the catalog a kind's own entry of models.catalog.providers points at, read and as written. Empty when it names none
func overrideAddress(cfg *config.Config, kind string) (string, string) {
	if !cfg.GetBool(modelsconfig.CatalogEnabled) {
		return "", ""
	}
	providers, _ := cfg.Get(modelsconfig.CatalogProviders).(map[string]any)
	entry, _ := providers[kind].(map[string]any)
	written, _ := cfg.Written(modelsconfig.CatalogProviders).(map[string]any)
	writtenEntry, _ := written[kind].(map[string]any)
	return strings.TrimSpace(text(entry["url"])), strings.TrimSpace(text(writtenEntry["url"]))
}

// Block of a catalog a kind's own entry of models.catalog.providers points at, read again once it is older than the refresh interval or
// when refresh asks. nil when it names none or it can't be read
func (m *Models) override(cfg *config.Config, kind string, refresh bool) map[string]any {
	target, shown := overrideAddress(cfg, kind)
	if target == "" {
		return nil
	}
	s := m.of(cfg)
	s.mu.Lock()
	held, ok := s.overrides[target]
	waiting := time.Now().Before(s.manifestRetry["override:"+target])
	s.mu.Unlock()
	if ok && !refresh && time.Since(held.at) < m.RefreshInterval(cfg) || waiting {
		return block(held.data, kind)
	}
	data := s.getManifest(cfg.Getenv, target, shown)
	s.mu.Lock()
	if data == nil {
		s.manifestRetry["override:"+target] = time.Now().Add(manifestRetry)
	} else {
		delete(s.manifestRetry, "override:"+target)
		s.overrides[target] = heldManifest{data: data, at: time.Now()}
	}
	s.mu.Unlock()
	if data == nil {
		return block(held.data, kind)
	}
	return block(data, kind)
}

// Block of a kind's own catalog as last read, nothing fetched. nil when none was read
func (m *Models) heldOverride(cfg *config.Config, kind string) map[string]any {
	target, _ := overrideAddress(cfg, kind)
	if target == "" {
		return nil
	}
	s := m.of(cfg)
	s.mu.Lock()
	defer s.mu.Unlock()
	return block(s.overrides[target].data, kind)
}

// Models the kind's catalog curates, in its order: its own catalog's block first, otherwise the online catalog's, otherwise what its plugin
// curates. The list every kind's model list and default model start from
func (m *Models) KindList(cfg *config.Config, spec provider.Spec, refresh bool) []string {
	var ids []string
	for _, model := range m.Manifest(cfg, spec.Name, refresh) {
		ids = append(ids, model.ID)
	}
	if len(ids) > 0 {
		return ids
	}
	if len(spec.StaticModels) > 0 {
		return slices.Clone(spec.StaticModels)
	}
	return slices.Clone(spec.FallbackModels)
}

// Model the catalog labels the kind's default: its own catalog's block first, then the online catalog from what is held or kept, the
// shipped catalog else. Nothing is fetched
func (m *Models) ManifestDefault(cfg *config.Config, kind string) string {
	s := m.of(cfg)
	s.mu.Lock()
	held := s.manifest
	s.mu.Unlock()
	for _, source := range []func() map[string]any{
		func() map[string]any { return m.heldOverride(cfg, kind) },
		func() map[string]any { return held },
		func() map[string]any { kept, _ := s.readManifest(); return kept },
		shipped,
	} {
		for _, model := range manifestModels(block(source(), kind)) {
			if model.Default {
				return model.ID
			}
		}
	}
	return ""
}

// RefreshInterval returns Keep lists for, at least a minute.
func (m *Models) RefreshInterval(cfg *config.Config) time.Duration {
	return cfg.GetDuration(modelsconfig.KeptFor)
}

// Fetches the online catalog again now, the addresses that failed asked again too. false while it is turned off
func (m *Models) RefreshCatalogs(cfg *config.Config) bool {
	if !cfg.GetBool(modelsconfig.CatalogEnabled) {
		return false
	}
	s := m.of(cfg)
	s.mu.Lock()
	clear(s.manifestRetry)
	s.mu.Unlock()
	return len(m.manifest(cfg, true)) > 0
}
