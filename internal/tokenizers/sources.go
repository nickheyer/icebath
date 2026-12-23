package tokenizers

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	tokenizersconfig "github.com/lotekrelay/icebath/v2/internal/tokenizers/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	tokenize "github.com/lotekrelay/icebath/v2/pkg/tokenizers"
	"github.com/lotekrelay/icebath/v2/pkg/tokenizers/tiktoken"
)

// Catalog provides model metadata, provider specs, and learned image token costs for a route (implemented by *models.Models).
type Catalog interface {
	Facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts
	Spec(route provider.Route) provider.Spec
	ImageCost(cfg *config.Config, route provider.Route) (int, bool)
}

// resolution caches candidate tokenizers for a route along with the lookup timestamp.
type resolution struct {
	sources []Source
	at      time.Time
}

// resolvedFor is the cache TTL for resolved route tokenizer candidates.
const resolvedFor = time.Minute

// resolvedKept is the maximum number of cached route resolutions.
const resolvedKept = 512

// hubPart matches a hub repository's owner or name.
var hubPart = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// routeKey identifies a route's model among the resolved routes.
func routeKey(cfg *config.Config, route provider.Route) string {
	return strings.Join([]string{cfg.Profile(), route.Provider, route.Spec, strings.TrimRight(route.BaseURL, "/"), route.Account, route.Model},
		"\x00")
}

// Tokenizers returns ordered candidate tokenizers for the route's model, resolving metadata and hub availability synchronously.
func (t *Tokenizers) Tokenizers(ctx context.Context, cfg *config.Config, route provider.Route) []Source {
	return t.sources(ctx, cfg, route, true)
}

// sources returns ordered candidate tokenizers for route (model facts repo, plugin sources, owner/name repo, then provider encoding).
// When wait is false, uncached metadata and hub checks run in the background without blocking.
func (t *Tokenizers) sources(ctx context.Context, cfg *config.Config, route provider.Route, wait bool) []Source {
	key := routeKey(cfg, route)
	t.mu.Lock()
	known, ok := t.resolved[key]
	t.mu.Unlock()
	fresh := ok && time.Since(known.at) < resolvedFor
	var candidates []Source
	switch {
	case fresh:
		candidates = known.sources
	case wait:
		candidates = t.candidates(ctx, cfg, route, t.facts(ctx, cfg, route))
		t.remember(key, candidates)
	case ok:
		candidates = known.sources
		t.resolve(cfg, route, key)
	default:
		// Use non-blocking candidates until model facts finish loading.
		candidates = t.candidates(ctx, cfg, route, provider.Facts{})
		t.resolve(cfg, route, key)
	}
	out := make([]Source, 0, len(candidates))
	for _, s := range candidates {
		if s.Repo == "" || t.published(ctx, cfg, s, wait) {
			out = append(out, s)
		}
	}
	return out
}

// facts returns model metadata from the catalog, or a minimal Facts entry if no catalog is configured.
func (t *Tokenizers) facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts {
	if t.catalog == nil {
		return provider.Facts{ID: route.Model}
	}
	return t.catalog.Facts(ctx, cfg, route)
}

// candidates builds a deduplicated list of candidate tokenizers in priority order.
func (t *Tokenizers) candidates(ctx context.Context, cfg *config.Config, route provider.Route, facts provider.Facts) []Source {
	var out []Source
	add := func(s Source) {
		for _, have := range out {
			if have.key() == s.key() || s.Repo != "" && strings.EqualFold(have.Repo, s.Repo) && have.Revision == s.Revision {
				return
			}
		}
		out = append(out, s)
	}
	if repo, revision, ok := hubRepo(facts.Repo); ok {
		add(Source{Repo: repo, Revision: revision, Chat: Template})
	}
	for _, s := range t.Registry.Tokenizers(ctx, cfg, route) {
		add(s)
	}
	if repo, ok := listedRepo(route.Model); ok {
		add(Source{Repo: repo, Chat: Template})
	}
	if t.catalog != nil {
		if s, ok := encodingSource(t.catalog.Spec(route).Encoding); ok {
			add(s)
		}
	}
	return out
}

// remember caches resolved tokenizer candidates for key, evicting expired entries when full.
func (t *Tokenizers) remember(key string, sources []Source) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.resolved) >= resolvedKept {
		for old, r := range t.resolved {
			if time.Since(r.at) >= resolvedFor {
				delete(t.resolved, old)
			}
		}
	}
	t.resolved[key] = resolution{sources: sources, at: time.Now()}
}

// resolve refreshes candidate tokenizers for key in the background if not already in progress.
func (t *Tokenizers) resolve(cfg *config.Config, route provider.Route, key string) {
	t.mu.Lock()
	if t.resolving[key] {
		t.mu.Unlock()
		return
	}
	t.resolving[key] = true
	t.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		candidates := t.candidates(ctx, cfg, route, t.facts(ctx, cfg, route))
		t.remember(key, candidates)
		t.mu.Lock()
		delete(t.resolving, key)
		t.mu.Unlock()
	}()
}

// RepoSource parses an owner/name[@revision] hub repository string into a Template-framed Source.
func RepoSource(stated string) (Source, bool) {
	repo, revision, ok := hubRepo(stated)
	return Source{Repo: repo, Revision: revision, Chat: Template}, ok
}

// hubRepo parses an owner/name[@revision] string into repository name and revision.
func hubRepo(stated string) (string, string, bool) {
	stated = strings.TrimSpace(stated)
	if !repoName().MatchString(stated) {
		return "", "", false
	}
	repo, revision, _ := strings.Cut(stated, "@")
	return repo, revision, true
}

// listedRepo extracts a hub repository ID when id is formatted as owner/name.
func listedRepo(id string) (string, bool) {
	owner, name, ok := strings.Cut(strings.TrimSpace(id), "/")
	if !ok || !hubPart().MatchString(owner) || !hubPart().MatchString(name) {
		return "", false
	}
	return owner + "/" + name, true
}

// encodingSource returns a Source for the named tiktoken encoding using OpenAI cookbook or plain framing.
func encodingSource(name string) (Source, bool) {
	spec, ok := tiktoken.Lookup(strings.TrimSpace(name))
	if !ok {
		return Source{}, false
	}
	if spec.Cookbook == nil {
		return Source{Encoding: spec.Name, Chat: Plain}, true
	}
	return Source{Encoding: spec.Name, Chat: OpenAI}, true
}

// hubCheck records whether a hub repository contains readable tokenizer files. Unanswered entries are transient and not persisted.
type hubCheck struct {
	Readable   bool      `json:"readable"`
	At         time.Time `json:"at"`
	Unanswered bool      `json:"-"`
}

// recheckAfter is how long a negative hub check result is cached.
const recheckAfter = 24 * time.Hour

// checksName is the filename storing cached hub availability checks.
const checksName = "hub-checks.json"

// fresh reports whether the answer is recent enough to use without asking the hub again.
func (c hubCheck) fresh() bool {
	switch {
	case c.Unanswered:
		return time.Since(c.At) < retryAfter
	case c.Readable:
		return time.Since(c.At) < refreshAfter
	}
	return time.Since(c.At) < recheckAfter
}

// hubChecks caches and persists hub repository availability results.
type hubChecks struct {
	mu       sync.Mutex
	loaded   bool
	answers  map[string]hubCheck
	checking map[string]bool
	// looked caches whether each repository directory is complete on disk.
	looked map[string]folderLook
	// saving serializes writes to the availability cache file.
	saving sync.Mutex
}

// folderLook caches the completeness check result and timestamp for a repository directory.
type folderLook struct {
	whole bool
	at    time.Time
}

// hubBase returns the configured hub base URL.
func hubBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(cfg.GetString(tokenizersconfig.Hub), tokenizersconfig.HubURL), "/")
}

// hubHeaders returns authorization headers for hub requests when a token is configured.
func hubHeaders(cfg *config.Config) map[string]string {
	headers := map[string]string{}
	if token := cmp.Or(cfg.Getenv("HF_TOKEN"), cfg.Getenv("HUGGING_FACE_HUB_TOKEN")); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return headers
}

// hubFolder returns the local cache directory for a repository and revision.
func (t *Tokenizers) hubFolder(repo, revision string) string {
	// Hub repository names are case-insensitive, so lowercase the path to avoid duplicate caches.
	return filepath.Join(t.Folder(), "hub", filepath.FromSlash(strings.ToLower(repo)), sanitize(cmp.Or(revision, "main")))
}

// published reports whether a repository is cached locally or confirmed by the hub to contain supported tokenizer files.
// Hub queries require Offer downloads to be enabled. When wait is false, stale checks trigger a background refresh.
func (t *Tokenizers) published(ctx context.Context, cfg *config.Config, s Source, wait bool) bool {
	if t.held(s) != nil || t.saved(s) {
		return true
	}
	if !cfg.GetBool(tokenizersconfig.Fetch) {
		return false
	}
	key := hubBase(cfg) + "|" + strings.ToLower(s.Repo) + "@" + cmp.Or(s.Revision, "main")
	check, known := t.checks.answer(t.Folder(), key)
	switch {
	case known && check.fresh():
		return check.Readable
	case wait:
		return t.ask(ctx, cfg, s, key).Readable
	}
	if t.checks.start(key) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			t.ask(ctx, cfg, s, key)
			t.checks.done(key)
		}()
	}
	return known && check.Readable
}

// lookedFor is how long a local cache completeness check is cached in memory.
const lookedFor = time.Minute

// mark records the cached completeness status for folder.
func (t *Tokenizers) mark(folder string, whole bool) {
	t.checks.mu.Lock()
	if t.checks.looked == nil {
		t.checks.looked = map[string]folderLook{}
	}
	t.checks.looked[folder] = folderLook{whole: whole, at: time.Now()}
	t.checks.mu.Unlock()
}

// saved reports whether all required files for s are cached on disk, rate-limiting filesystem checks to once per minute.
func (t *Tokenizers) saved(s Source) bool {
	folder := t.hubFolder(s.Repo, s.Revision)
	t.checks.mu.Lock()
	look, ok := t.checks.looked[folder]
	t.checks.mu.Unlock()
	if ok && time.Since(look.at) < lookedFor {
		return look.whole
	}
	kept, err := readRecord(folder)
	whole := err == nil && kept.whole(folder)
	t.mark(folder, whole)
	return whole
}

// answer returns the cached hub check for key, loading persisted results on first call.
func (h *hubChecks) answer(folder, key string) (hubCheck, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.loaded {
		h.loaded = true
		if h.answers == nil {
			h.answers = map[string]hubCheck{}
		}
		if data, err := os.ReadFile(filepath.Join(folder, checksName)); err == nil {
			var kept map[string]hubCheck
			if json.Unmarshal(data, &kept) == nil {
				maps.Copy(h.answers, kept)
			}
		}
	}
	check, ok := h.answers[key]
	return check, ok
}

// start marks key as actively checking and returns false if a check is already running.
func (h *hubChecks) start(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.checking == nil {
		h.checking = map[string]bool{}
	}
	if h.checking[key] {
		return false
	}
	h.checking[key] = true
	return true
}

// done marks the check under the key as finished.
func (h *hubChecks) done(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.checking, key)
}

// record stores a hub check result and persists non-transient entries to disk.
func (h *hubChecks) record(folder, key string, check hubCheck) {
	h.mu.Lock()
	if h.answers == nil {
		h.answers = map[string]hubCheck{}
	}
	h.answers[key] = check
	h.mu.Unlock()
	if check.Unanswered {
		return
	}
	h.saving.Lock()
	defer h.saving.Unlock()
	h.mu.Lock()
	kept := map[string]hubCheck{}
	for key, check := range h.answers {
		if !check.Unanswered {
			kept[key] = check
		}
	}
	h.mu.Unlock()
	data, err := json.MarshalIndent(kept, "", "  ")
	if err == nil {
		err = fsx.Write(filepath.Join(folder, checksName), data, 0o644)
	}
	if err != nil {
		log.Debug().Err(err).Msg("failed to persist hub tokenizer availability cache")
	}
}

// ask queries the hub API for the files in s at its revision and records whether any supported tokenizer exists.
func (t *Tokenizers) ask(ctx context.Context, cfg *config.Config, s Source, key string) hubCheck {
	target := hubBase(cfg) + "/api/models/" + s.Repo + "/revision/" + url.PathEscape(cmp.Or(s.Revision, "main"))
	answer, err := models.GetJSON(ctx, cfg, target, 15*time.Second, hubHeaders(cfg))
	check := hubCheck{At: time.Now()}
	status := models.Status(err)
	switch {
	case err != nil && status != http.StatusNotFound && status != http.StatusGone:
		check.Unanswered = true
	case err == nil:
		data, _ := json.Marshal(answer)
		var info revisionInfo
		if json.Unmarshal(data, &info) == nil {
			names := make([]string, 0, len(info.Siblings))
			for _, f := range info.Siblings {
				names = append(names, f.Name)
			}
			check.Readable = tokenize.Readable(names)
		}
	}
	t.checks.record(t.Folder(), key, check)
	return check
}
