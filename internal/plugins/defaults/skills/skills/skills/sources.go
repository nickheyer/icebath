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

// One skill a registry offers, as a search finds it
type Meta struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Registry it comes from, such as official or clawhub
	Source     string `json:"source"`
	Identifier string `json:"identifier"`
	// builtin, trusted or community
	Trust string `json:"trust_level"`
	// GitHub repository and path of the skill in it, when it has one
	Repo string   `json:"repo,omitempty"`
	Path string   `json:"path,omitempty"`
	Tags []string `json:"tags"`
	// What the registry says of it besides: its provider, category, owner, installs, pages and audits
	Extra map[string]any `json:"extra,omitempty"`
}

// Text of an extra field, empty when it has none
func (m Meta) extra(key string) string {
	if v, ok := m.Extra[key]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// Source as the user reads it: a GitHub tap's provider in place of github
func (m Meta) Label() string {
	if provider := m.extra("provider"); m.Source == "github" && provider != "" {
		return provider
	}
	return m.Source
}

// Category the registry files the skill under, empty for none
func (m Meta) Category() string {
	return m.extra("category")
}

// One file of a skill a registry delivered, by its path in the skill's folder
type File struct {
	Path string
	Data []byte
}

// A skill a registry delivered, waiting for quarantine, the scan and its install
type Bundle struct {
	Name       string
	Files      []File
	Source     string
	Identifier string
	Trust      string
	Metadata   map[string]any
}

// Content of a file of the bundle by its exact path
func (b *Bundle) file(path string) ([]byte, bool) {
	for _, f := range b.Files {
		if f.Path == path {
			return f.Data, true
		}
	}
	return nil, false
}

// Sets a file of the bundle in place when its path is there, otherwise adds it
func (b *Bundle) set(path string, data []byte) {
	for i := range b.Files {
		if b.Files[i].Path == path {
			b.Files[i].Data = data
			return
		}
	}
	b.Files = append(b.Files, File{Path: path, Data: data})
}

// A registry skills are found in and fetched from
type Source interface {
	ID() string
	// Skills matching the query, at most limit. A source that can narrow by a GitHub tap's provider does so before the limit
	Search(ctx context.Context, query string, limit int, provider string) []Meta
	// The skill's files, nil when the source does not have it or could not deliver it
	Fetch(ctx context.Context, identifier string) *Bundle
	// What the source says of the skill, nil when it does not have it
	Inspect(ctx context.Context, identifier string) *Meta
	// Revision the skill's upstream is at now, empty when the source can't tell without fetching it
	Revision(ctx context.Context, identifier string) string
}

// Order of trust levels, the most trusted highest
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

// Whether the query, lower case, is in the fields joined with spaces, lists joined with spaces too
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

// First n of a list
func head[T any](list []T, n int) []T {
	return list[:max(0, min(n, len(list)))]
}

// Results without repeated identifiers, the more trusted copy kept at the place the first was seen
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

// Every source of the hub in the order it is asked: the official skills, the index, the registries, a URL, GitHub with the user's taps
func (r *run) sources() ([]Source, error) {
	taps, err := r.taps()
	if err != nil {
		return nil, err
	}
	return []Source{
		&official{r: r}, &indexSource{r: r}, &skillsSh{r: r}, &wellKnown{r: r}, &urlSource{r: r},
		&githubSource{r: r, taps: append(slices.Clone(defaultTaps), taps...)}, &clawhub{r: r}, &lobehub{r: r}, &browseSh{r: r},
	}, nil
}

// Sources the centralized index stands in for while it answers a search of every source
var indexed = map[string]bool{"github": true, "skills-sh": true, "clawhub": true, "lobehub": true, "well-known": true}

// Registries asked when the index found nothing for a query, GitHub left out to spare its anonymous rate limit
var fallbacks = map[string]bool{"skills-sh": true, "clawhub": true, "lobehub": true, "well-known": true}

// How long the registries asked after an index miss get
const fallbackBudget = 8 * time.Second

// Provider a source filter names, lower case, empty when it names a source
func providerOf(filter string) string {
	value := strings.ToLower(strings.TrimSpace(filter))
	for _, provider := range tapProviders {
		if strings.ToLower(provider) == value {
			return value
		}
	}
	return ""
}

// Sources a filter asks: one source and the official one, or all of them with the index in place of the registries it covers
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
		if effective != "all" && id != effective && id != "official" || stands && indexed[id] {
			continue
		}
		out = append(out, src)
	}
	return out
}

// How many skills a source found
type Count struct {
	Source string
	N      int
}

// What a search of several sources found: the results in the order the sources answered, how many each found, and those that did not
// answer in time
type found struct {
	results  []Meta
	counts   []Count
	timedOut []string
	// Closed once every search started ended, those still going when time ran out included
	settled []<-chan struct{}
}

// Asks the sources at once until the deadline, results merged as each answers. A source still working when time runs out keeps going
// for a while, so what it finds is cached for the next search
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

// Asks the sources a filter selects at once, then the registries the index covers when it found nothing for a query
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
		if fallbacks[src.ID()] && !slices.Contains(active, src) {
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

// Search of the sources a filter selects, without repeats, the most trusted first, at most limit
func (r *run) unified(ctx context.Context, sources []Source, query, filter string, limit int) []Meta {
	return head(r.searched(ctx, sources, query, filter).skills, limit)
}

// Search of the sources a filter selects, without repeats, the most trusted first
func (r *run) searched(ctx context.Context, sources []Source, query, filter string) *gathered {
	began := time.Now()
	got := r.parallel(ctx, sources, query, nil, filter, 30*time.Second, nil)
	results := dedupe(got.results)
	slices.SortStableFunc(results, func(a, b Meta) int { return rank(b.Trust) - rank(a.Trust) })
	return listOf(results, got, began)
}

// Skills asked of each source when browsing from the command line, and from a screen
var (
	browseLimits = map[string]int{"skills-index": 1_000_000, "official": 200, "skills-sh": 200, "well-known": 50, "github": 200, "clawhub": 500,
		"lobehub": 500, "browse-sh": 500}
	screenLimits = map[string]int{"skills-index": 5000, "official": 100, "skills-sh": 100, "well-known": 25, "github": 100, "clawhub": 50,
		"lobehub": 50, "browse-sh": 500}
)

// One page of browsing
type Page struct {
	Skills []Meta
	// Page shown, from 1, of how many
	Page, Pages int
	// Skills of every page, and the place of the page's first among them
	Total, Start int
	// How many official skills there are
	Official int
	// How many skills each source found, in the order they answered
	Counts []Count
	// Sources that did not answer in time
	TimedOut []string
}

// Every skill the sources a filter selects offer: no repeats, the most trusted first, official ones before others of their trust, then by
// name. Done hears of each source as it answers. A screen asks the sources for fewer skills than the command line
func (r *run) browsed(ctx context.Context, sources []Source, filter string, screen bool, done func(source string, n int)) *gathered {
	began := time.Now()
	limits := browseLimits
	if screen {
		limits = screenLimits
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

// How long a list the registries answered serves the page that asked for it again, so paging through it or opening the page again asks
// none of them: short beside the hour the registries keep their own answers and the six hours the index is kept
const listKept = 2 * time.Minute

// Most lists kept at once
const listsKept = 4

// A list the registries answered: every skill without repeats in the order it is shown and how many of them are official, how many each
// source found in the order they answered, the sources that did not answer in time and when the searches still going for those end, and
// when the asking began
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

// Whether the list answers a request now: it holds a skill and is young, and when sources were too slow it serves only while their
// searches go on, so once they end the next request asks again and finds what they found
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

// One page of the list, from 1, of the size given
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

// A gather of a list going on, its list in once it is done
type gathering struct {
	done chan struct{}
	list *gathered
}

// Key of a list the registries answer: the profile's skills folder, the kind of list, the filter, the words, and the repositories GitHub
// is searched in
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

// The list of the key, and whether this request asked the registries for it: the one kept while it holds, the one a gather going on brings
// once it is done, otherwise the one read gathers now, kept for the requests after it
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
	// A request that went away may have read less than one that stays would, so what it gathered serves it alone and those waiting gather
	// their own
	if ctx.Err() != nil {
		return list, true, nil
	}
	h.listing.Lock()
	mine.list = list
	h.keepList(key, list)
	h.listing.Unlock()
	return list, true, nil
}

// Keeps a list for the requests after it, the oldest let go when as many are kept as may be. One that holds no skill is never kept, so
// asking again really asks. Called with the listing lock held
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

// Lets go of every list kept, so the next request asks the registries again
func (h *Hub) forgetLists() {
	h.listing.Lock()
	defer h.listing.Unlock()
	h.lists = nil
}
