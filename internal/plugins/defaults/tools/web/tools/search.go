package tools

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/web/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// Standard request sizes so nearby search limits can share cached responses.
var buckets = []int{10, 20, 50, 100}

func bucket(limit int) int {
	for _, size := range buckets {
		if limit <= size {
			return size
		}
	}
	return buckets[len(buckets)-1]
}

// answer returns cached or freshly fetched search results deduplicated in-flight and sliced to limit.
func (r *registrant) answer(ctx context.Context, call *tools.Call, backend web.Backend, query string, limit int) (*web.Results, error) {
	cfg := call.Env.Config
	key := memoKey{profile: cfg.Profile(), backend: backend.Name, query: normalQuery(query), limit: bucket(limit)}
	results := r.memo.get(cfg, key)
	if results == nil {
		lock := r.memo.flight(key)
		lock.Lock()
		defer lock.Unlock()
		if results = r.memo.get(cfg, key); results == nil {
			fetched, rescued, err := r.call(ctx, cfg, backend, query, key.limit)
			if err != nil {
				return nil, err
			}
			if !rescued {
				r.memo.put(cfg, key, fetched)
			}
			results = fetched
		}
	}
	if results.Data != nil && len(results.Data.Web) > limit {
		results = results.Clone()
		results.Data.Web = results.Data.Web[:limit]
	}
	return results, nil
}

// call executes a backend search and falls back to RescueSearch if eligible.
func (r *registrant) call(ctx context.Context, cfg *config.Config, backend web.Backend, query string, limit int) (*web.Results, bool, error) {
	results, err := r.searchOnce(ctx, cfg, backend, query, limit)
	if err == nil && results == nil {
		results = web.Failed("")
	}
	if err == nil && results.Success || !r.backends.Rescues(cfg, backend) {
		return results, false, err
	}
	failure := ""
	if err != nil {
		failure = err.Error()
	} else {
		failure = results.Error
	}
	rescued, err := r.backends.RescueSearch(ctx, cfg, backend.Name, failure, query, limit)
	return rescued, err == nil, err
}

// searchOnce invokes either the backend's free-tier ring or its direct Search implementation.
func (r *registrant) searchOnce(ctx context.Context, cfg *config.Config, backend web.Backend, query string, limit int) (*web.Results, error) {
	if ctx.Err() != nil {
		return web.Failed("Interrupted"), nil
	}
	if backend.Free != nil && backend.Free.Used != nil && backend.Free.Used(cfg) {
		results, err := r.backends.FreeSearch(ctx, cfg, backend.Name, query, limit)
		if err != nil && !backend.Free.Raises {
			return web.Failed(web.Failure(backend.Title, "search", err)), nil
		}
		return results, err
	}
	return backend.Search(ctx, cfg, query, limit)
}

// spaces matches a run of whitespace, compiled on first use.
var spaces = lazyRegexp(`\s+`)

// normalQuery normalizes case and whitespace so equivalent queries share cache entries.
func normalQuery(query string) string {
	return spaces().ReplaceAllString(strings.ToLower(strings.TrimSpace(query)), " ")
}

type memoKey struct {
	profile, backend, query string
	limit                   int
}

type memoEntry struct {
	expires time.Time
	results *web.Results
}

// memo caches recent search results and provides per-key singleflight locks.
type memo struct {
	mu      sync.Mutex
	entries map[memoKey]memoEntry
	locks   map[memoKey]*sync.Mutex
}

func newMemo() *memo {
	return &memo{entries: map[memoKey]memoEntry{}, locks: map[memoKey]*sync.Mutex{}}
}

// get returns a cloned cached result if enabled and unexpired.
func (m *memo) get(cfg *config.Config, key memoKey) *web.Results {
	if !cfg.GetBool(webconfig.CacheEnabled) {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[key]
	if !ok || !time.Now().Before(entry.expires) {
		delete(m.entries, key)
		return nil
	}
	return entry.results.Clone()
}

// put stores a successful search result and evicts expired entries.
func (m *memo) put(cfg *config.Config, key memoKey, results *web.Results) {
	if !cfg.GetBool(webconfig.CacheEnabled) || results == nil || !results.Success {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, entry := range m.entries {
		if !now.Before(entry.expires) {
			delete(m.entries, k)
		}
	}
	m.entries[key] = memoEntry{expires: now.Add(ttl(cfg)), results: results.Clone()}
}

// flight returns the per-key mutex used to serialize concurrent misses, pruning idle locks above 256.
func (m *memo) flight(key memoKey) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lock, ok := m.locks[key]; ok {
		return lock
	}
	if len(m.locks) > 256 {
		for k, lock := range m.locks {
			if lock.TryLock() {
				lock.Unlock()
				delete(m.locks, k)
			}
		}
	}
	lock := &sync.Mutex{}
	m.locks[key] = lock
	return lock
}

// ttl returns the configured cache lifetime.
func ttl(cfg *config.Config) time.Duration {
	return cfg.GetDuration(webconfig.CacheTTLMinutes)
}
