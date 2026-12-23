package web

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"

	"github.com/lotekrelay/icebath/v2/internal/config"
	ddgsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/ddgs/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// query contains normalized search parameters passed to each engine.
type query struct {
	text, region, safesearch, timelimit string
}

// split returns a region's country and language codes (for example, "us" and "en" for "us-en").
func split(region string) (string, string) {
	country, language, _ := strings.Cut(region, "-")
	return country, language
}

// engine pairs a search provider name with its search implementation.
type engine struct {
	provider string
	search   func(ctx context.Context, b *browser, q query) ([]result, error)
}

// result represents a single raw search hit from an engine.
type result struct {
	title, href, body string
}

// hit constructs a normalized result with cleaned text and URL.
func hit(title, href, body string) result {
	return result{title: normalText(title), href: normalURL(href), body: normalText(body)}
}

// tags matches an HTML tag in result text, compiled on first use.
var tags = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`<.*?>`) })

// normalText strips HTML tags, unescapes entities, normalizes to NFC, drops control/unassigned runes, and collapses whitespace.
func normalText(text string) string {
	text = norm.NFC.String(html.UnescapeString(tags().ReplaceAllString(text, "")))
	text = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z) {
			return r
		}
		return -1
	}, text)
	return strs.Line(text)
}

// normalURL percent-decodes address and converts spaces to '+' signs.
func normalURL(address string) string {
	return strings.ReplaceAll(unquote(address), " ", "+")
}

// unquote percent-decodes text while leaving malformed escape sequences intact.
func unquote(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			if decoded, err := hex.DecodeString(text[i+1 : i+3]); err == nil {
				b.Write(decoded)
				i += 2
				continue
			}
		}
		b.WriteByte(text[i])
	}
	return strings.ToValidUTF8(b.String(), "\uFFFD")
}

// lookup queries search engines, merges and ranks results, and trims them to limit.
func lookup(ctx context.Context, cfg *config.Config, text string, limit int) ([]web.Hit, error) {
	if text == "" {
		return nil, errors.New("query is mandatory.")
	}
	q, proxy, err := read(cfg, text)
	if err != nil {
		return nil, err
	}
	connections := transport(cfg, proxy)
	defer connections.CloseIdleConnections()
	results, err := gather(ctx, cfg, connections, proxy != nil, q, limit)
	if err != nil {
		return nil, err
	}
	hits := make([]web.Hit, len(results))
	for i, r := range results {
		hits[i] = web.Hit{Title: r.title, URL: r.href, Description: r.body, Position: i + 1}
	}
	return hits, nil
}

// read parses search parameters and proxy configuration from cfg.
func read(cfg *config.Config, text string) (query, *url.URL, error) {
	q := query{
		text:       text,
		region:     cfg.GetString(ddgsconfig.Region),
		safesearch: strings.ToLower(cfg.GetString(ddgsconfig.SafeSearch)),
		timelimit:  cfg.GetString(ddgsconfig.TimeLimit),
	}
	switch {
	case strings.Count(q.region, "-") != 1:
		return query{}, nil, fmt.Errorf("invalid %s %q: expected country-language format such as us-en", ddgsconfig.Region, q.region)
	case !slices.Contains([]string{"on", "moderate", "off"}, q.safesearch):
		return query{}, nil, fmt.Errorf("invalid %s %q: expected on, moderate, or off", ddgsconfig.SafeSearch, q.safesearch)
	case !slices.Contains([]string{"", "d", "w", "m", "y"}, q.timelimit):
		return query{}, nil, fmt.Errorf("invalid %s %q: expected d, w, m, or y", ddgsconfig.TimeLimit, q.timelimit)
	}
	proxy, err := proxyURL(cfg.GetString(ddgsconfig.Proxy))
	return q, proxy, err
}

// proxyURL parses a proxy setting, expanding "tb" to the Tor Browser SOCKS5 address.
func proxyURL(setting string) (*url.URL, error) {
	setting = strings.TrimSpace(setting)
	switch setting {
	case "":
		return nil, nil
	case "tb":
		setting = "socks5h://127.0.0.1:9150"
	}
	address, err := url.Parse(setting)
	if err != nil || address.Scheme == "" || address.Host == "" {
		return nil, fmt.Errorf("invalid %s %q: expected a proxy URL such as socks5h://127.0.0.1:9150", ddgsconfig.Proxy, setting)
	}
	return address, nil
}

// transport clones the configured HTTP transport and applies any custom proxy URL.
func transport(cfg *config.Config, proxy *url.URL) *http.Transport {
	connections := httpx.Transport(cfg.Getenv).Clone()
	if proxy != nil {
		connections.Proxy = http.ProxyURL(proxy)
	}
	return connections
}

// run tracks an in-flight search on a single engine.
type run struct {
	engine  engine
	over    chan struct{}
	results []result
	err     error
}

func (r *run) done() bool {
	select {
	case <-r.over:
		return true
	default:
		return false
	}
}

// gather queries engines concurrently in batches, skipping duplicate providers once one responds, until limit results are collected.
func gather(ctx context.Context, cfg *config.Config, connections *http.Transport, proxied bool, q query, limit int) ([]result, error) {
	ctx, stop := context.WithCancel(ctx)
	var started []*run
	defer func() {
		stop()
		for _, r := range started {
			<-r.over
		}
	}()
	engines := order()
	providers := map[string]bool{}
	for _, e := range engines {
		providers[e.provider] = true
	}
	workers := min(len(providers), (limit+9)/10+1)
	finished := make(chan struct{}, len(engines))
	answered := map[string]bool{}
	pages := merge{best: map[string]result{}, counts: map[string]int{}}
	var pending []*run
	var failure error
	for i, e := range engines {
		if answered[e.provider] {
			continue
		}
		r := &run{engine: e, over: make(chan struct{})}
		go func() {
			r.results, r.err = e.search(ctx, newBrowser(cfg, connections, proxied), q)
			close(r.over)
			finished <- struct{}{}
		}()
		started = append(started, r)
		pending = append(pending, r)
		if len(pending) >= workers || i+1 >= workers {
			if err := wait(ctx, pending, finished); err != nil {
				return nil, err
			}
			var running []*run
			for _, p := range pending {
				switch {
				case !p.done():
					running = append(running, p)
				case p.err != nil:
					failure = p.err
				case len(p.results) > 0:
					pages.add(p.results)
					answered[p.engine.provider] = true
				}
			}
			pending = running
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(pages.keys) >= limit {
			break
		}
	}
	ranked := rank(pages.results(), q.text)
	switch {
	case len(ranked) > 0:
		return ranked[:min(limit, len(ranked))], nil
	case failure != nil:
		return nil, failure
	}
	return nil, errors.New("No results found.")
}

// wait blocks until all runs finish, any run fails, the per-request timeout expires, or ctx is canceled.
func wait(ctx context.Context, runs []*run, finished <-chan struct{}) error {
	timer := time.NewTimer(patience)
	defer timer.Stop()
	for {
		over := true
		for _, r := range runs {
			switch {
			case !r.done():
				over = false
			case r.err != nil:
				return nil
			}
		}
		if over {
			return nil
		}
		select {
		case <-finished:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// merge deduplicates results by URL, keeping the longest description and counting matching engines.
type merge struct {
	keys   []string
	best   map[string]result
	counts map[string]int
}

func (m *merge) add(results []result) {
	for _, r := range results {
		if kept, ok := m.best[r.href]; !ok || utf8.RuneCountInString(r.body) > utf8.RuneCountInString(kept.body) {
			m.best[r.href] = r
		}
		if m.counts[r.href] == 0 {
			m.keys = append(m.keys, r.href)
		}
		m.counts[r.href]++
	}
}

// results returns merged hits sorted by descending engine count, preserving insertion order on ties.
func (m *merge) results() []result {
	keys := slices.Clone(m.keys)
	slices.SortStableFunc(keys, func(a, b string) int { return m.counts[b] - m.counts[a] })
	out := make([]result, len(keys))
	for i, key := range keys {
		out[i] = m.best[key]
	}
	return out
}

// rank prioritizes Wikipedia results, then title+body matches, title matches, body matches, and remaining results, excluding Wikimedia category pages.
func rank(results []result, text string) []result {
	var words []string
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_' }) {
		if utf8.RuneCountInString(word) >= 3 {
			words = append(words, word)
		}
	}
	matches := func(text string) bool {
		text = strings.ToLower(text)
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(text, word) })
	}
	var groups [5][]result
	for _, r := range results {
		if strings.Contains(r.title, "Category:") && strings.Contains(r.title, "Wikimedia") {
			continue
		}
		title, body := matches(r.title), matches(r.body)
		group := 4
		switch {
		case strings.Contains(r.href, "wikipedia.org"):
			group = 0
		case title && body:
			group = 1
		case title:
			group = 2
		case body:
			group = 3
		}
		groups[group] = append(groups[group], r)
	}
	return slices.Concat(groups[:]...)
}
