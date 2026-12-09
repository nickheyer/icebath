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
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/unicode/norm"

	"github.com/nickheyer/icebath/v2/internal/config"
	ddgsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/webbackends/ddgs/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// query is one search, in the form that every engine receives.
type query struct {
	text, region, safesearch, timelimit string
}

// split returns a region's country and language, such as us and en for us-en.
func split(region string) (string, string) {
	country, language, _ := strings.Cut(region, "-")
	return country, language
}

// engine is a search engine that ddgs asks, with the provider that serves its index: one answer per provider is enough.
type engine struct {
	provider string
	search   func(ctx context.Context, b *browser, q query) ([]result, error)
}

// result is one hit in an engine's format.
type result struct {
	title, href, body string
}

// Result with its fields normalized the way ddgs keeps them
func hit(title, href, body string) result {
	return result{title: normalText(title), href: normalURL(href), body: normalText(body)}
}

var tags = regexp.MustCompile(`<.*?>`)

// normalText returns the text without tags, with unescaped entities, without control, format, private and unassigned characters, and
// with collapsed whitespace.
func normalText(text string) string {
	text = norm.NFC.String(html.UnescapeString(tags.ReplaceAllString(text, "")))
	text = strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z) {
			return r
		}
		return -1
	}, text)
	return strs.Line(text)
}

// Address percent-decoded, its spaces as plus signs
func normalURL(address string) string {
	return strings.ReplaceAll(unquote(address), " ", "+")
}

// Percent escapes decoded, one that is malformed kept as written: Python's unquote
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

// lookup returns the search hits: it asks the engines, then merges, ranks and cuts their results to the limit.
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

// read returns the search from the settings and its proxy, or an error for the invalid setting.
func read(cfg *config.Config, text string) (query, *url.URL, error) {
	q := query{
		text:       text,
		region:     cfg.GetString(ddgsconfig.Region),
		safesearch: strings.ToLower(cfg.GetString(ddgsconfig.SafeSearch)),
		timelimit:  cfg.GetString(ddgsconfig.TimeLimit),
	}
	switch {
	case strings.Count(q.region, "-") != 1:
		return query{}, nil, fmt.Errorf("%s is %q, not a country and a language such as us-en.", ddgsconfig.Region, q.region)
	case !slices.Contains([]string{"on", "moderate", "off"}, q.safesearch):
		return query{}, nil, fmt.Errorf("%s is %q, not on, moderate or off.", ddgsconfig.SafeSearch, q.safesearch)
	case !slices.Contains([]string{"", "d", "w", "m", "y"}, q.timelimit):
		return query{}, nil, fmt.Errorf("%s is %q, not d, w, m or y.", ddgsconfig.TimeLimit, q.timelimit)
	}
	proxy, err := proxyURL(cfg.GetString(ddgsconfig.Proxy))
	return q, proxy, err
}

// proxyURL returns the setting's proxy, or nil when the setting is empty. tb is the Tor Browser proxy.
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
		return nil, fmt.Errorf("%s is %q, not a proxy address such as socks5h://127.0.0.1:9150.", ddgsconfig.Proxy, setting)
	}
	return address, nil
}

// transport returns one search's connections for the settings' profile, through the setting's proxy when it is set, otherwise through
// the profile's proxy.
func transport(cfg *config.Config, proxy *url.URL) *http.Transport {
	connections := httpx.Transport(cfg.Getenv).Clone()
	if proxy != nil {
		connections.Proxy = http.ProxyURL(proxy)
	}
	return connections
}

// run is one engine's running search.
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

// gather asks the engines a few at a time, and skips an engine after another engine with its provider answered, until there are enough
// pages. Then it stops the running engines and waits for them. When no engine answered, it returns the last engine failure.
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

// wait waits until every run ended or one failed, up to a request's patience, like concurrent.futures' wait for the first exception. It
// returns the search's error when the search ends first.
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

// Results of several engines, each page once with the longest body given for it, counting the engines that gave it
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

// Pages given by the most engines first, the first given first among equals
func (m *merge) results() []result {
	keys := slices.Clone(m.keys)
	slices.SortStableFunc(keys, func(a, b string) int { return m.counts[b] - m.counts[a] })
	out := make([]result, len(keys))
	for i, key := range keys {
		out[i] = m.best[key]
	}
	return out
}

// rank orders the results: Wikipedia first, then pages that match a query word in title and body, in the title, in the body, and the
// rest. Wikimedia category pages are left out. Words have three letters or more.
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
