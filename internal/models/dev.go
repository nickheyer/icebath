package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unsafe"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Time a failed fetch is not tried again, and a stale copy is used before another try
	devRetry = 5 * time.Minute
	// Longest one fetch of the registry takes
	devDeadline = 15 * time.Second
)

// Copy of the models.dev registry a profile holds: what was read, when, and the fetch in flight
type registry struct {
	mu      sync.Mutex
	data    map[string]any
	fetched time.Time
	// No fetch before this, after one failed
	retry time.Time
	// A fetch runs, in the background or for a caller
	fetching bool
	// One fetch at a time
	fetch sync.Mutex
	// One read of the disk copy at a time, taken without mu, so what needs mu alone never waits for the disk copy to be decoded
	load sync.Mutex
	// warned records the override values and catalog_provider settings already warned of as unusable.
	warned map[string]bool
	// version counts the registries held, and folded maps each registry provider to its model ids by their case-folded spelling, made
	// for the registry held when first asked for.
	version uint64
	folded  map[string]foldedIDs
}

// Ids of a provider's models in the registry by their case folded spelling, each list in the order of the alphabet, with the models they
// were read from, which keeps the address they are told apart by from going to other models while this is kept
type foldedIDs struct {
	models map[string]any
	at     unsafe.Pointer
	ids    map[string][]string
}

// Holds the registry read, dropping what was made of the one before. Called with mu held
func (r *registry) hold(data map[string]any) {
	r.data, r.version, r.folded = data, r.version+1, nil
}

// Reads the disk copy of the registry into memory while none is held, one read at a time and outside mu: a caller that waited for the read
// of another takes what it read
func (s *state) holdDisk() {
	r := &s.dev
	r.load.Lock()
	defer r.load.Unlock()
	r.mu.Lock()
	held := len(r.data) > 0
	r.mu.Unlock()
	if held {
		return
	}
	disk := s.loadDev()
	if len(disk) == 0 {
		return
	}
	info, err := os.Stat(s.file(devCache))
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.data) > 0 {
		return
	}
	r.hold(disk)
	if err == nil && time.Since(info.ModTime()) >= 0 {
		r.fetched = info.ModTime()
	}
}

// Registry of the profile served from memory, then its disk copy of any age, then one fetch. A stale copy is used while a fetch in the
// background replaces it. Without the network, or with Fetch details off, only what is held or on disk is served
func (m *Models) registry(cfg *config.Config, network bool) map[string]any {
	s := m.of(cfg)
	r := &s.dev
	r.mu.Lock()
	empty := len(r.data) == 0
	r.mu.Unlock()
	if empty {
		s.holdDisk()
	}
	kept := cfg.GetDuration(modelsconfig.KeptFor)
	network = network && cfg.GetBool(modelsconfig.DevEnabled)
	r.mu.Lock()
	data, fresh := r.data, time.Since(r.fetched) < kept
	if !network || (len(data) > 0 && fresh) || time.Now().Before(r.retry) {
		r.mu.Unlock()
		return data
	}
	if len(data) > 0 {
		// Stale: a five minute grace before the next try, and a fetch in the background
		if grace := time.Now().Add(devRetry - kept); grace.After(r.fetched) {
			r.fetched = grace
		}
		if !r.fetching {
			r.fetching = true
			go func() {
				r.fetch.Lock()
				defer r.fetch.Unlock()
				m.refreshDev(cfg, "background")
			}()
		}
		r.mu.Unlock()
		return data
	}
	r.fetching = true
	r.mu.Unlock()
	r.fetch.Lock()
	defer r.fetch.Unlock()
	r.mu.Lock()
	if len(r.data) > 0 {
		data := r.data
		r.fetching = false
		r.mu.Unlock()
		return data
	}
	r.mu.Unlock()
	return m.refreshDev(cfg, "foreground")
}

// Fetches the registry, asking only for a change when one is held, keeping the answer on disk and in memory. What is held after it
func (m *Models) refreshDev(cfg *config.Config, where string) map[string]any {
	data, _ := m.fetchRegistry(cfg, where)
	return data
}

// RefreshDev fetches the models.dev registry now, asking only for a change when one is held, and keeps it. It returns the reason the
// registry can't be read. It is nil when the registry answers, or when Fetch details is off.
func (m *Models) RefreshDev(cfg *config.Config) error {
	if !cfg.GetBool(modelsconfig.DevEnabled) {
		return nil
	}
	r := &m.of(cfg).dev
	r.fetch.Lock()
	defer r.fetch.Unlock()
	_, err := m.fetchRegistry(cfg, "asked")
	if errors.Is(err, errNotModified) {
		return nil
	}
	return err
}

// fetchRegistry fetches the registry, asking only for a change when one is held, and saves the reply on disk and in memory. It returns
// the registry held after it, and the reason the fetch failed.
func (m *Models) fetchRegistry(cfg *config.Config, where string) (map[string]any, error) {
	s := m.of(cfg)
	r := &s.dev
	r.mu.Lock()
	held := r.data
	r.mu.Unlock()
	data, etag, err := fetchDev(cfg, s, len(held) > 0)
	// The registry is kept on disk before the lock is taken, so nothing waits on the lock while a copy of it is written
	if err == nil {
		if err := writeJSON(s.file(devCache), data); err != nil {
			log.Debug().Err(err).Msg("Failed to save models.dev disk cache")
		}
		if etag != "" {
			if err := fsx.Write(s.file(devTag), []byte(etag), 0o600); err != nil {
				log.Debug().Err(err).Msg("Failed to save models.dev ETag")
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetching = false
	switch {
	case err == nil:
		r.hold(data)
		r.fetched, r.retry = time.Now(), time.Time{}
		count := 0
		for _, entry := range data {
			if p, ok := entry.(map[string]any); ok {
				models, _ := p["models"].(map[string]any)
				count += len(models)
			}
		}
		log.Debug().Msgf("Refreshed models.dev registry (%s): %d providers, %d total models", where, len(data), count)
	case errors.Is(err, errNotModified) && len(r.data) > 0:
		r.fetched, r.retry = time.Now(), time.Time{}
		log.Debug().Msgf("models.dev registry unchanged (304 Not Modified, %s), cache re-confirmed fresh", where)
	case errors.Is(err, errNotModified):
		os.Remove(s.file(devTag))
		r.retry = time.Now().Add(devRetry)
		log.Warn().Msgf("models.dev returned 304 but there is no cached registry (%s). Cleared ETag sidecar, will refetch unconditionally",
			where)
	default:
		r.retry = time.Now().Add(devRetry)
		log.Debug().Msgf("models.dev refresh failed (%s), retry suppressed for %ds: %v", where, int(devRetry.Seconds()), err)
	}
	if errors.Is(err, errNotModified) && len(r.data) > 0 {
		err = nil
	}
	return r.data, err
}

const (
	devCache = "models_dev_cache.json"
	devTag   = "models_dev_cache.etag"
)

var errNotModified = errors.New("models.dev registry not modified")

// One download of the registry, conditional on the ETag kept when asked
func fetchDev(cfg *config.Config, s *state, conditional bool) (map[string]any, string, error) {
	target := strings.TrimSpace(cfg.GetString(modelsconfig.DevURL))
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if conditional {
		if tag, err := os.ReadFile(s.file(devTag)); err == nil && strings.TrimSpace(string(tag)) != "" {
			headers["If-None-Match"] = strings.TrimSpace(strings.TrimPrefix(string(tag), "\xef\xbb\xbf"))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), devDeadline)
	defer cancel()
	reply, err := send(ctx, cfg.Getenv, "GET", target, headers, nil, 10*time.Second, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", fmt.Errorf("The model list from models.dev took longer than %s.", strs.Span(devDeadline))
		}
		return nil, "", err
	}
	if reply.status == 304 {
		return nil, "", errNotModified
	}
	if reply.status >= 400 {
		return nil, "", fmt.Errorf("models.dev answered with HTTP status %d.", reply.status)
	}
	data, ok := reply.object(), true
	if len(data) == 0 {
		ok = false
	}
	if !ok {
		return nil, "", errors.New("models.dev sent a model list that is empty or can't be read.")
	}
	return data, reply.header.Get("ETag"), nil
}

// Disk copy of the registry, a corrupt or empty one set aside so it is fetched again rather than served empty
func (s *state) loadDev() map[string]any {
	path := s.file(devCache)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var data map[string]any
	if err == nil {
		err = json.Unmarshal([]byte(strings.TrimPrefix(string(raw), "\xef\xbb\xbf")), &data)
	}
	if err == nil && len(data) > 0 {
		return data
	}
	log.Warn().Err(err).Msg("models.dev disk cache is corrupt or empty, quarantining (will refetch from network)")
	if err := os.Rename(path, path+".corrupt"); err != nil {
		log.Debug().Err(err).Msg("Could not quarantine corrupt models.dev cache")
	}
	os.Remove(s.file(devTag))
	return nil
}

// models.dev provider id of the route: its kind's, or for an endpoint of its own the one its catalog_provider setting names, which may be
// a kind's name or a models.dev id the registry has
func (m *Models) devID(cfg *config.Config, route provider.Route) string {
	if spec, ok := m.providers.RouteSpec(route); ok && spec.ModelsDevID != "" {
		return spec.ModelsDevID
	}
	instance, ok := m.providers.Instance(cfg, route.Provider)
	if !ok {
		return ""
	}
	named := strings.TrimSpace(instance.Settings.GetString(providerconfig.CatalogProvider))
	if named == "" {
		return ""
	}
	if spec, ok := m.providers.Spec(named); ok && spec.ModelsDevID != "" {
		return spec.ModelsDevID
	}
	for _, spec := range m.providers.Specs() {
		if spec.ModelsDevID == named {
			return named
		}
	}
	if _, ok := m.registry(cfg, false)[named]; ok {
		return named
	}
	s := m.of(cfg)
	s.dev.mu.Lock()
	first := !s.dev.warned["catalog:"+route.Provider+"\x00"+named]
	s.dev.warned["catalog:"+route.Provider+"\x00"+named] = true
	s.dev.mu.Unlock()
	if first {
		written := strings.TrimSpace(instance.Settings.WrittenString(providerconfig.CatalogProvider))
		log.Warn().Msgf("providers.%s: catalog_provider %q is neither an Icebath provider id nor a models.dev id; ignoring",
			route.Provider, written)
	}
	return ""
}

// Models of the route's provider in the registry, nil when it has none
func (m *Models) devModels(cfg *config.Config, route provider.Route, network bool) map[string]any {
	_, models := m.devOf(cfg, route, network)
	return models
}

// Id in the registry of the route's provider and its models there, nil when it has none
func (m *Models) devOf(cfg *config.Config, route provider.Route, network bool) (string, map[string]any) {
	id := m.devID(cfg, route)
	if id == "" {
		return "", nil
	}
	p, _ := m.registry(cfg, network)[id].(map[string]any)
	models, _ := p["models"].(map[string]any)
	return id, models
}

// Models of a provider in the registry, with their ids by their case folded spelling
type devIndex struct {
	models map[string]any
	folded map[string][]string
}

// Models of the route's provider in the registry with their ids by their case folded spelling, made once for each registry held. None when
// it has none
func (m *Models) devSet(cfg *config.Config, route provider.Route, network bool) devIndex {
	id, models := m.devOf(cfg, route, network)
	if len(models) == 0 {
		return devIndex{models: models}
	}
	at := reflect.ValueOf(models).UnsafePointer()
	r := &m.of(cfg).dev
	r.mu.Lock()
	made, ok := r.folded[id]
	version := r.version
	r.mu.Unlock()
	if ok && made.at == at {
		return devIndex{models: models, folded: made.ids}
	}
	ids := map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(models)) {
		key := folded(name)
		ids[key] = append(ids[key], name)
	}
	r.mu.Lock()
	if r.version == version {
		if r.folded == nil {
			r.folded = map[string]foldedIDs{}
		}
		r.folded[id] = foldedIDs{models: models, at: at, ids: ids}
	}
	r.mu.Unlock()
	return devIndex{models: models, folded: ids}
}

// Spelling of an id that every spelling of it ignoring case shares, as strings.EqualFold tells them alike: each letter as the least of the
// letters it folds to and from
func folded(id string) string {
	var out strings.Builder
	out.Grow(len(id))
	for _, letter := range id {
		least := letter
		for other := unicode.SimpleFold(letter); other != letter; other = unicode.SimpleFold(other) {
			least = min(least, other)
		}
		out.WriteRune(least)
	}
	return out.String()
}

// devEntries returns the registry entries the model goes by: the exact id, then the ids that match it regardless of case, in alphabetical
// order.
func devEntries(set devIndex, model string) []devMatch {
	var out []devMatch
	if entry, ok := set.models[model].(map[string]any); ok {
		out = append(out, devMatch{model, entry})
	}
	for _, id := range set.folded[folded(model)] {
		if entry, ok := set.models[id].(map[string]any); ok && id != model {
			out = append(out, devMatch{id, entry})
		}
	}
	return out
}

type devMatch struct {
	id    string
	entry map[string]any
}

// limit returns a positive limit of an entry, such as its context or output. It is 0 when the entry does not state it.
func limit(entry map[string]any, key string) int {
	limits, _ := entry["limit"].(map[string]any)
	if n, ok := limits[key].(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

// devFacts returns the facts of the model with the id in the registry block of the route's provider, as held. Nothing is fetched. ok is
// false when the block does not list the model.
func (m *Models) devFacts(cfg *config.Config, route provider.Route, id string) (provider.Facts, bool) {
	for _, match := range devEntries(m.devSet(cfg, route, false), id) {
		facts := Dev(id, match.entry)
		return facts, true
	}
	return provider.Facts{}, false
}

// Registered returns the facts of every model in the registry block of the route's provider, newest first, then by id. The registry is
// fetched when network allows it and none is held. It is empty when the route's kind has no models.dev id.
func (m *Models) Registered(cfg *config.Config, route provider.Route, network bool) []provider.Facts {
	models := m.devModels(cfg, route, network)
	rows := make([]provider.Facts, 0, len(models))
	for _, id := range slices.Sorted(maps.Keys(models)) {
		if entry, ok := models[id].(map[string]any); ok {
			rows = append(rows, Dev(id, entry))
		}
	}
	slices.SortStableFunc(rows, func(a, b provider.Facts) int { return b.Released.Compare(a.Released) })
	return rows
}
