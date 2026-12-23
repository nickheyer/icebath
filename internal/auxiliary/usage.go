package auxiliary

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// KeepWait bounds post-call usage pricing and persistence so cancelled callers do not hang.
const KeepWait = 10 * time.Second

// Spent summarizes completed auxiliary calls for a task (and optional caller label) within a profile.
type Spent struct {
	Task string
	// For identifies the caller sharing a common task (for example, an extension name); empty for direct task calls.
	For string
	// Calls and aggregated token usage.
	Calls int
	Usage provider.Usage
	// Total known cost in USD and count of calls with unknown pricing.
	USD      float64
	Unpriced int
	// Served records the service tier reported by the most recent call (for example, "flex"), or empty if unreported.
	Served string
}

// tally accumulates call counts, token usage, cost, and last-seen tier.
type tally struct {
	calls, unpriced int
	usage           provider.Usage
	usd             float64
	served          string
}

type tallyKey struct {
	profile, task, of string
}

// tallies stores per-process auxiliary usage keyed by profile, task, and caller.
type tallies struct {
	mu   sync.Mutex
	kept map[tallyKey]*tally
}

// spend records a completed call's usage and estimated cost under cfg's profile.
func (a *Auxiliary) spend(ctx context.Context, cfg *config.Config, task, of string, route provider.Route, usage *provider.Usage) {
	used := provider.Usage{}
	if usage != nil {
		used = *usage
	}
	usd, priced := 0.0, false
	if a.models != nil && used != (provider.Usage{}) {
		pricing, cancel := context.WithTimeout(context.WithoutCancel(ctx), KeepWait)
		cost := a.models.Cost(pricing, cfg, route, used)
		cancel()
		usd, priced = cost.Amount(), cost.USD != nil
	}
	a.spent.mu.Lock()
	defer a.spent.mu.Unlock()
	key := tallyKey{profile: cfg.Profile(), task: task, of: of}
	kept := a.spent.kept[key]
	if kept == nil {
		kept = &tally{}
		a.spent.kept[key] = kept
	}
	kept.add(&tally{calls: 1, usage: used, usd: usd, unpriced: 1})
	kept.served = used.Tier
	if priced {
		kept.unpriced--
	}
}

// add merges another tally into t.
func (t *tally) add(other *tally) {
	t.calls, t.unpriced, t.usd = t.calls+other.calls, t.unpriced+other.unpriced, t.usd+other.usd
	t.usage = t.usage.Add(other.usage)
}

// spend delegates usage recording to the attached Auxiliary host, if any.
func (r *Registry) spend(ctx context.Context, cfg *config.Config, task, of string, route provider.Route, usage *provider.Usage) {
	if r == nil || r.host == nil || cfg == nil {
		return
	}
	r.host.spend(ctx, cfg, task, of, route, usage)
}

// Spent returns per-task usage summaries for cfg's profile, sorted by task and caller.
func (a *Auxiliary) Spent(cfg *config.Config) []Spent {
	a.spent.mu.Lock()
	defer a.spent.mu.Unlock()
	var out []Spent
	for key, kept := range a.spent.kept {
		if key.profile == cfg.Profile() {
			out = append(out, Spent{Task: key.task, For: key.of, Calls: kept.calls, Usage: kept.usage, USD: kept.usd, Unpriced: kept.unpriced,
				Served: kept.served})
		}
	}
	slices.SortFunc(out, func(x, y Spent) int { return cmp.Or(cmp.Compare(x.Task, y.Task), cmp.Compare(x.For, y.For)) })
	return out
}

// Tallied returns per-profile usage summaries aggregated across callers per task.
func (a *Auxiliary) Tallied() map[string][]Spent {
	a.spent.mu.Lock()
	defer a.spent.mu.Unlock()
	summed := map[tallyKey]*tally{}
	for key, kept := range a.spent.kept {
		task := tallyKey{profile: key.profile, task: key.task}
		if summed[task] == nil {
			summed[task] = &tally{}
		}
		summed[task].add(kept)
	}
	out := map[string][]Spent{}
	for key, kept := range summed {
		out[key.profile] = append(out[key.profile], Spent{Task: key.task, Calls: kept.calls, Usage: kept.usage, USD: kept.usd,
			Unpriced: kept.unpriced})
	}
	for profile := range out {
		slices.SortFunc(out[profile], func(x, y Spent) int { return cmp.Compare(x.Task, y.Task) })
	}
	return out
}

// Delete drops usage tallies for a deleted profile.
func (a *Auxiliary) Delete(profile string) error {
	a.spent.mu.Lock()
	defer a.spent.mu.Unlock()
	for key := range a.spent.kept {
		if key.profile == profile {
			delete(a.spent.kept, key)
		}
	}
	return nil
}

// Move migrates usage tallies from old profile name to renamed.
func (a *Auxiliary) Move(old, renamed string) ([]string, error) {
	a.spent.mu.Lock()
	defer a.spent.mu.Unlock()
	for key, kept := range a.spent.kept {
		if key.profile != old {
			continue
		}
		delete(a.spent.kept, key)
		moved := tallyKey{profile: renamed, task: key.task, of: key.of}
		if had := a.spent.kept[moved]; had != nil {
			had.add(kept)
			continue
		}
		a.spent.kept[moved] = kept
	}
	return nil, nil
}
