package auxiliary

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// KeepWait is the longest the bookkeeping of a helper call that answered may take, its price looked up and its usage stored, whatever
// stopped the caller
const KeepWait = 10 * time.Second

// What the calls of one task of a profile took in this process, on every route they answered on
type Spent struct {
	Task string
	// Whom the calls were made for under a task several share, such as an extension asking through the task of questions of extensions;
	// empty for the task's own calls
	For string
	// Calls that answered, and the tokens they took
	Calls int
	Usage provider.Usage
	// USD of the calls whose price is known, and how many answered on a route with no known price
	USD      float64
	Unpriced int
	// Tier the last call that answered was served at, by its name in the answer, such as flex. Empty where the answer named none
	Served string
}

// The calls of one task of a profile as they are counted, and the tier the last of them was served at
type tally struct {
	calls, unpriced int
	usage           provider.Usage
	usd             float64
	served          string
}

type tallyKey struct {
	profile, task, of string
}

// Tallies of the calls of every task of every profile that answered in this process
type tallies struct {
	mu   sync.Mutex
	kept map[tallyKey]*tally
}

// Counts one call of the task that answered for the profile of the settings, made for whom of is, with the tokens it took and what they
// cost on the route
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

// Adds another tally to this one
func (t *tally) add(other *tally) {
	t.calls, t.unpriced, t.usd = t.calls+other.calls, t.unpriced+other.unpriced, t.usd+other.usd
	t.usage = t.usage.Add(other.usage)
}

// Counts a call of the task that answered for the host the registry is part of. Nothing for tasks of no host
func (r *Registry) spend(ctx context.Context, cfg *config.Config, task, of string, route provider.Route, usage *provider.Usage) {
	if r == nil || r.host == nil || cfg == nil {
		return
	}
	r.host.spend(ctx, cfg, task, of, route, usage)
}

// What the calls of each task of the profile of the settings took in this process, by the task's name and whom they were made for; tasks
// that made none left out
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

// Every profile's tallies, for the measures of the calls, by profile then task, the calls of a task made for others summed with its own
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

// Lets go of the tallies of a deleted profile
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

// Moves the tallies of a profile to its new name once it was renamed. It says nothing of what it moved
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
