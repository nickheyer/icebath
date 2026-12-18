package skills

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Meta describes a discoverable skill returned from a registry search.
type Meta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Registry identifier such as "official" or "clawhub".
	Source     string `json:"source"`
	Identifier string `json:"identifier"`
	// Trust classification: builtin, trusted, or community.
	Trust string `json:"trust_level"`
	// Backing GitHub repository and skill path within it, if any.
	Repo string   `json:"repo,omitempty"`
	Path string   `json:"path,omitempty"`
	Tags []string `json:"tags"`
	// Additional registry fields such as provider, category, owner, installs, URLs, and audits.
	Extra map[string]any `json:"extra,omitempty"`
}

// extra returns the string value of an Extra field, or an empty string if absent.
func (m Meta) extra(key string) string {
	if v, ok := m.Extra[key]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// Label returns the display source name, substituting a GitHub tap provider when present.
func (m Meta) Label() string {
	if provider := m.extra("provider"); m.Source == "github" && provider != "" {
		return provider
	}
	return m.Source
}

// Category returns the registry category for this skill, or an empty string if unset.
func (m Meta) Category() string {
	return m.extra("category")
}

// File stores a single file payload fetched for a skill bundle.
type File struct {
	Path string
	Data []byte
}

// Bundle holds downloaded files and provenance metadata pending security scanning and install.
type Bundle struct {
	Name       string
	Files      []File
	Source     string
	Identifier string
	Trust      string
	Metadata   map[string]any
}

// file returns the contents of the file at exact path within the bundle.
func (b *Bundle) file(path string) ([]byte, bool) {
	for _, f := range b.Files {
		if f.Path == path {
			return f.Data, true
		}
	}
	return nil, false
}

// set overwrites an existing bundle file at path or appends a new entry.
func (b *Bundle) set(path string, data []byte) {
	for i := range b.Files {
		if b.Files[i].Path == path {
			b.Files[i].Data = data
			return
		}
	}
	b.Files = append(b.Files, File{Path: path, Data: data})
}

// Hard ceilings on a downloaded skill bundle, far above what the security scan already flags (maxFiles, maxTotalKB), so an archive
// or repository that unpacks to an enormous tree is refused before it exhausts memory or disk.
const (
	bundleFilesMax = 1000
	bundleBytesMax = 64 << 20
)

// oversized describes why a bundle of files files totalling size bytes exceeds the bundle ceilings, or returns "" when it fits.
func oversized(files int, size int64) string {
	switch {
	case files > bundleFilesMax:
		return fmt.Sprintf("it holds more than %d files", bundleFilesMax)
	case size > bundleBytesMax:
		return fmt.Sprintf("it unpacks to more than %d MB", bundleBytesMax>>20)
	}
	return ""
}

// size returns the total bytes of the bundle's files.
func (b *Bundle) size() int64 {
	var total int64
	for _, f := range b.Files {
		total += int64(len(f.Data))
	}
	return total
}

// Source abstracts a skill registry supporting search, download, inspection, and revision checks.
type Source interface {
	ID() string
	// Search returns up to limit skills matching query, pre-filtered by GitHub tap provider when supported.
	Search(ctx context.Context, query string, limit int, provider string) []Meta
	// Fetch downloads a skill bundle, returning nil when unavailable.
	Fetch(ctx context.Context, identifier string) *Bundle
	// Inspect fetches metadata for identifier, returning nil when not found.
	Inspect(ctx context.Context, identifier string) *Meta
	// Revision returns the latest upstream revision without downloading, or empty when unsupported.
	Revision(ctx context.Context, identifier string) string
}

// rank maps a trust level string to an ordering weight, highest first.
func rank(trust string) int {
	switch trust {
	case "builtin":
		return 3
	case "trusted":
		return 2
	case "community":
		return 1
	}
	return 0
}

// matches reports whether lowercased joined fields contain query.
func matches(query string, fields ...any) bool {
	parts := make([]string, len(fields))
	for i, field := range fields {
		switch v := field.(type) {
		case []string:
			parts[i] = strings.Join(v, " ")
		default:
			parts[i] = fmt.Sprint(v)
		}
	}
	return strings.Contains(strings.ToLower(strings.Join(parts, " ")), query)
}

// head returns up to the first n elements of list.
func head[T any](list []T, n int) []T {
	return list[:max(0, min(n, len(list)))]
}

// dedupe removes duplicate identifiers while preserving order and keeping the highest-trust entry.
func dedupe(results []Meta) []Meta {
	at := map[string]int{}
	var out []Meta
	for _, m := range results {
		i, seen := at[m.Identifier]
		switch {
		case !seen:
			at[m.Identifier] = len(out)
			out = append(out, m)
		case rank(m.Trust) > rank(out[i].Trust):
			out[i] = m
		}
	}
	return out
}

// sources returns all configured skill sources in lookup priority order.
func (r *run) sources() ([]Source, error) {
	taps, err := r.taps()
	if err != nil {
		return nil, err
	}
	return []Source{
		&official{r: r}, &indexSource{r: r}, &skillsSh{r: r}, &wellKnown{r: r}, &urlSource{r: r},
		&githubSource{r: r, taps: append(slices.Clone(defaultTaps()), taps...)}, &clawhub{r: r}, &lobehub{r: r}, &browseSh{r: r},
	}, nil
}

// Sources covered by the centralized index when querying all sources.
var indexed = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"github": true, "skills-sh": true, "clawhub": true, "lobehub": true, "well-known": true}
})

// Registries queried as fallback after an index miss (excluding GitHub to preserve unauthenticated quota).
var fallbacks = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"skills-sh": true, "clawhub": true, "lobehub": true, "well-known": true}
})

// Timeout budget for fallback registry searches after an index miss.
const fallbackBudget = 8 * time.Second

// providerOf returns the lowercased provider name if filter selects a GitHub tap provider, or empty otherwise.
func providerOf(filter string) string {
	value := strings.ToLower(strings.TrimSpace(filter))
	for _, provider := range tapProviders() {
		if strings.ToLower(provider) == value {
			return value
		}
	}
	return ""
}

// active filters sources by source ID or provider, substituting skills-index when querying all sources.
func (r *run) active(ctx context.Context, sources []Source, filter string) []Source {
	effective := filter
	if providerOf(filter) != "" {
		effective = "all"
	}
	stands := false
	if effective == "all" {
		for _, src := range sources {
			if idx, ok := src.(*indexSource); ok && idx.available(ctx) {
				stands = true
			}
		}
	}
	var out []Source
	for _, src := range sources {
		id := src.ID()
		if effective != "all" && id != effective && id != "official" || stands && indexed()[id] {
			continue
		}
		out = append(out, src)
	}
	return out
}

// Count records how many skills a source returned.
type Count struct {
	Source string
	N      int
}

// found aggregates search results, per-source counts, timed-out source IDs, and completion channels.
type found struct {
	results  []Meta
	counts   []Count
	timedOut []string
	// Closed when all dispatched source searches finish, including searches outliving the caller deadline.
	settled []<-chan struct{}
}

// fanOut queries sources concurrently until deadline; slow searches continue briefly in the background to populate caches.
func (r *run) fanOut(ctx context.Context, sources []Source, query string, limits map[string]int, provider string, deadline time.Time,
	done func(source string, n int), into *found) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		for _, src := range sources {
			into.timedOut = append(into.timedOut, src.ID())
		}
		return
	}
	type answer struct {
		i       int
		results []Meta
	}
	answers := make(chan answer, len(sources))
	slots := make(chan struct{}, min(len(sources), 8))
	background, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	var wg sync.WaitGroup
	for i, src := range sources {
		limit, ok := limits[src.ID()]
		if !ok {
			limit = 50
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			answers <- answer{i, src.Search(background, query, limit, provider)}
		}()
	}
	settled := make(chan struct{})
	go func() {
		wg.Wait()
		cancel()
		close(settled)
	}()
	into.settled = append(into.settled, settled)
	finished := make([]bool, len(sources))
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	for range sources {
		select {
		case a := <-answers:
			finished[a.i] = true
			results := a.results
			if provider != "" {
				results = slices.DeleteFunc(results, func(m Meta) bool { return strings.ToLower(m.extra("provider")) != provider })
			}
			id := sources[a.i].ID()
			into.counts = append(into.counts, Count{id, len(results)})
			into.results = append(into.results, results...)
			if done != nil {
				done(id, len(results))
			}
		case <-timer.C:
			var late []string
			for i, src := range sources {
				if !finished[i] {
					late = append(late, src.ID())
				}
			}
			log.Debug().Msg("Skills browse timed out waiting for: " + strings.Join(late, ", "))
			into.timedOut = append(into.timedOut, late...)
			return
		}
	}
}

// parallel queries selected sources in parallel and falls back to individual registries if skills-index returns zero matches.
func (r *run) parallel(ctx context.Context, sources []Source, query string, limits map[string]int, filter string, timeout time.Duration,
	done func(source string, n int)) found {
	var out found
	active := r.active(ctx, sources, filter)
	if len(active) == 0 {
		return out
	}
	provider := providerOf(filter)
	deadline := time.Now().Add(timeout)
	r.fanOut(ctx, active, query, limits, provider, deadline, done, &out)
	if strings.TrimSpace(query) == "" || provider != "" || !slices.ContainsFunc(active, func(s Source) bool { return s.ID() == "skills-index" }) {
		return out
	}
	if !slices.ContainsFunc(out.counts, func(c Count) bool { return c.Source == "skills-index" && c.N == 0 }) {
		return out
	}
	var more []Source
	for _, src := range sources {
		if fallbacks()[src.ID()] && !slices.Contains(active, src) {
			more = append(more, src)
		}
	}
	if len(more) > 0 {
		r.fanOut(ctx, more, query, limits, provider, minTime(deadline, time.Now().Add(fallbackBudget)), done, &out)
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// unified returns up to limit deduplicated search results sorted by trust level.
func (r *run) unified(ctx context.Context, sources []Source, query, filter string, limit int) []Meta {
	return head(r.searched(ctx, sources, query, filter).skills, limit)
}

// searched queries matching sources, deduplicates results, and sorts by descending trust level.
func (r *run) searched(ctx context.Context, sources []Source, query, filter string) *gathered {
	began := time.Now()
	got := r.parallel(ctx, sources, query, nil, filter, 30*time.Second, nil)
	results := dedupe(got.results)
	slices.SortStableFunc(results, func(a, b Meta) int { return rank(b.Trust) - rank(a.Trust) })
	return listOf(results, got, began)
}

// Per-source item limits for CLI browsing and interactive screen browsing.
var (
	browseLimits = sync.OnceValue(func() map[string]int {
		return map[string]int{"skills-index": 1_000_000, "official": 200, "skills-sh": 200, "well-known": 50, "github": 200, "clawhub": 500,
			"lobehub": 500, "browse-sh": 500}
	})
	screenLimits = sync.OnceValue(func() map[string]int {
		return map[string]int{"skills-index": 5000, "official": 100, "skills-sh": 100, "well-known": 25, "github": 100, "clawhub": 50,
			"lobehub": 50, "browse-sh": 500}
	})
)

// Page represents a single paginated slice of browsed skills.
type Page struct {
	Skills []Meta
	// Current 1-based page number and total page count.
	Page, Pages int
	// Total skill count and 0-based start offset of this page.
	Total, Start int
	// Count of official built-in skills across the full list.
	Official int
	// Per-source match counts in response order.
	Counts []Count
	// Sources that did not finish before the deadline.
	TimedOut []string
}

// browsed collects and sorts all skills from matching sources (deduplicated, ordered by trust,
// official before non-official, then alphabetically by name). done receives progress per source.
func (r *run) browsed(ctx context.Context, sources []Source, filter string, screen bool, done func(source string, n int)) *gathered {
	began := time.Now()
	limits := browseLimits()
	if screen {
		limits = screenLimits()
	}
	got := r.parallel(ctx, sources, "", limits, filter, 30*time.Second, done)
	all := dedupe(got.results)
	slices.SortStableFunc(all, func(a, b Meta) int {
		if d := rank(b.Trust) - rank(a.Trust); d != 0 {
			return d
		}
		if (a.Source == "official") != (b.Source == "official") {
			if a.Source == "official" {
				return -1
			}
			return 1
		}
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return listOf(all, got, began)
}

// Short-lived in-memory cache TTL for gathered browse/search lists across pagination requests.
const listKept = 2 * time.Minute

// Maximum number of gathered lists retained in memory.
const listsKept = 4

// gathered caches a sorted skill list along with fetch counts, timeouts, settlement channels, and timestamp.
type gathered struct {
	skills   []Meta
	official int
	counts   []Count
	timedOut []string
	settled  []<-chan struct{}
	at       time.Time
}

func listOf(skills []Meta, got found, began time.Time) *gathered {
	out := &gathered{skills: skills, counts: got.counts, timedOut: got.timedOut, settled: got.settled, at: began}
	for _, m := range skills {
		if m.Source == "official" {
			out.official++
		}
	}
	return out
}

// holds reports whether g is still fresh enough to reuse; lists with timed-out sources
// remain reusable only while their background fetches are still running.
func (g *gathered) holds(now time.Time) bool {
	if len(g.skills) == 0 || now.Sub(g.at) >= listKept {
		return false
	}
	if len(g.timedOut) == 0 {
		return true
	}
	for _, settled := range g.settled {
		select {
		case <-settled:
		default:
			return true
		}
	}
	return false
}

// page extracts a 1-based paginated slice from the gathered list.
func (g *gathered) page(page, size int) Page {
	size = max(1, min(size, 100))
	pages := max(1, (len(g.skills)+size-1)/size)
	page = max(1, min(page, pages))
	start := (page - 1) * size
	out := Page{Page: page, Pages: pages, Total: len(g.skills), Start: start, Counts: slices.Clone(g.counts), TimedOut: slices.Clone(g.timedOut),
		Official: g.official}
	if start < len(g.skills) {
		out.Skills = slices.Clone(g.skills[start:min(len(g.skills), start+size)])
	}
	return out
}

// gathering tracks an in-flight list fetch so concurrent callers coalesce.
type gathering struct {
	done chan struct{}
	list *gathered
}

// listKey builds the cache key from the profile directory, list kind, filter, query, and configured GitHub taps.
func listKey(r *run, sources []Source, kind, filter, query string) string {
	parts := []string{r.scope.Dir(), kind, filter, query}
	for _, src := range sources {
		if gh, ok := src.(*githubSource); ok {
			for _, t := range gh.taps {
				parts = append(parts, t.Repo+"\x01"+t.Path+"\x01"+t.Bucket)
			}
		}
	}
	return strings.Join(parts, "\x00")
}

// list returns a cached gathered list when valid, waits on an in-flight gather for key,
// or executes read once and caches the completed result.
func (h *Hub) list(ctx context.Context, key string, read func() *gathered) (*gathered, bool, error) {
	h.listing.Lock()
	if list := h.lists[key]; list != nil && list.holds(time.Now()) {
		h.listing.Unlock()
		return list, false, nil
	}
	if going := h.gathering[key]; going != nil {
		h.listing.Unlock()
		select {
		case <-going.done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if going.list != nil {
			return going.list, false, nil
		}
		return read(), true, nil
	}
	mine := &gathering{done: make(chan struct{})}
	if h.gathering == nil {
		h.gathering = map[string]*gathering{}
	}
	h.gathering[key] = mine
	h.listing.Unlock()
	defer func() {
		h.listing.Lock()
		if h.gathering[key] == mine {
			delete(h.gathering, key)
		}
		h.listing.Unlock()
		close(mine.done)
	}()
	list := read()
	// Do not publish incomplete results from a canceled caller into the shared cache.
	if ctx.Err() != nil {
		return list, true, nil
	}
	h.listing.Lock()
	mine.list = list
	h.keepList(key, list)
	h.listing.Unlock()
	return list, true, nil
}

// keepList caches a non-empty list, evicting the oldest entry if at capacity; caller must hold h.listing.
func (h *Hub) keepList(key string, list *gathered) {
	delete(h.lists, key)
	if len(list.skills) == 0 {
		return
	}
	if h.lists == nil {
		h.lists = map[string]*gathered{}
	}
	for len(h.lists) >= listsKept {
		oldest := ""
		for k, l := range h.lists {
			if oldest == "" || l.at.Before(h.lists[oldest].at) {
				oldest = k
			}
		}
		delete(h.lists, oldest)
	}
	h.lists[key] = list
}

// forgetLists clears all cached gathered lists.
func (h *Hub) forgetLists() {
	h.listing.Lock()
	defer h.listing.Unlock()
	h.lists = nil
}
