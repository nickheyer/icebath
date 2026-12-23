package osv

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	osvconfig "github.com/lotekrelay/icebath/v2/internal/osv/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Named pairs a package specifier with the launcher command and ecosystem used to parse it.
type Named struct {
	// Launcher command that invoked the package, or "" for standalone specifiers
	Launcher string
	// OSV ecosystem for the package (npm or PyPI)
	Ecosystem string
	// Raw package specifier token
	Token string
}

// Screen checks packages for malware advisories and returns block messages keyed by input index.
// Fresh cached entries are reused. Uncached packages are queried in batches of 1000, clean packages are cached,
// and only flagged packages fetch full summaries individually. If a summary lookup fails, the package is still
// blocked with its advisory IDs. If a batch request fails, those packages fall back to individual queries.
func Screen(ctx context.Context, cfg *config.Config, named []Named) map[int]string {
	out := map[int]string{}
	cached := load(cachePath(cfg))
	now := float64(time.Now().UnixNano()) / 1e9
	var asked []Package
	var from []int
	for i, n := range named {
		name, version := Parse(n.Launcher, n.Ecosystem, n.Token)
		if name == "" {
			continue
		}
		if known, ok := cached[n.Ecosystem+"|"+name+"|"+version]; ok && now < known.Expiry {
			if known.Result != nil {
				out[i] = *known.Result
			}
			continue
		}
		asked, from = append(asked, Package{Ecosystem: n.Ecosystem, Name: name, Version: version}), append(from, i)
	}
	// Packages to look up one by one, with the malware advisories the batch answer listed for each, nil where the batch query failed.
	var single []int
	listed := map[int][]string{}
	clean := map[string]answer{}
	expiry := now + cfg.GetDuration(osvconfig.CacheTTL).Seconds()
	for start := 0; start < len(asked); start += batchMost {
		chunk := asked[start:min(len(asked), start+batchMost)]
		ids, err := batch(ctx, cfg, chunk)
		if err != nil {
			if ctx.Err() != nil {
				return out
			}
			log.Debug().Int("packages", len(chunk)).Err(httpx.Unaddressed(err)).Msg("OSV batch malware check failed, falling back to individual package lookups")
			single = append(single, from[start:start+len(chunk)]...)
			continue
		}
		for i, list := range ids {
			list = slices.DeleteFunc(list, func(id string) bool { return !strings.HasPrefix(id, "MAL-") })
			if len(list) == 0 {
				clean[chunk[i].Ecosystem+"|"+chunk[i].Name+"|"+chunk[i].Version] = answer{Expiry: expiry}
				continue
			}
			single, listed[from[start+i]] = append(single, from[start+i]), slices.Compact(slices.Sorted(slices.Values(list)))
		}
	}
	if len(clean) > 0 {
		storeAll(cachePath(cfg), clean, now)
	}
	messages := make([]string, len(single))
	slots := make(chan struct{}, readers)
	var wg sync.WaitGroup
	for at, i := range single {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			messages[at] = Check(ctx, cfg, named[i].Launcher, named[i].Ecosystem, named[i].Token)
		}()
	}
	wg.Wait()
	blocked := map[string]answer{}
	for at, i := range single {
		message := messages[at]
		if message == "" && len(listed[i]) > 0 {
			// Cache and return an ID-only block when the summary lookup fails so later offline calls still block it.
			name, version := Parse(named[i].Launcher, named[i].Ecosystem, named[i].Token)
			message = fmt.Sprintf("Blocked %s package %s due to known malware advisories (%s).", named[i].Ecosystem, name,
				strings.Join(listed[i], ", "))
			blocked[named[i].Ecosystem+"|"+name+"|"+version] = answer{Expiry: expiry, Result: &message}
		}
		if message != "" {
			out[i] = message
		}
	}
	if len(blocked) > 0 {
		storeAll(cachePath(cfg), blocked, now)
	}
	return out
}
