package server

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Keeps what sessions hold of providers and accounts in step with them, as the provider host tells of each change: the provider and model
// a session picked for itself, the settings it runs with over its profile's, such as the account choice it holds, and the retries armed
// for an account to reset. A session that named a provider or account removed drops that choice, one that named a renamed one takes the
// new name. The sessions this process runs and those no live process runs are carried here. One another live process runs is carried by
// that process as it hears of the change. What it changed, as phrases such as 2 sessions
func (a *Agent) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	var said []string
	store, err := a.store()
	if err != nil {
		return said, err
	}
	profile := cfg.Profile()
	touched := map[string]bool{}
	a.mu.Lock()
	runs := maps.Clone(a.runs)
	a.mu.Unlock()
	for id, r := range runs {
		r.mu.Lock()
		if r.profile != profile {
			r.mu.Unlock()
			continue
		}
		picked := change.Account == "" && r.provider == change.Provider
		if picked && change.To == "" {
			r.provider, r.model = "", ""
		} else if picked {
			r.provider = change.To
		}
		values, base := carriedOverrides(cfg, r.overrides, change)
		r.mu.Unlock()
		// The accounts the session is on go with their provider or account, as its settings do
		seated, err := r.seat.Follow(change)
		if err != nil {
			return a.followed(touched, 0), err
		}
		if values != nil || base != nil {
			kept, err := keepCarried(ctx, store, id, values, base)
			if err != nil {
				return a.followed(touched, 0), err
			}
			r.mu.Lock()
			r.overrides = kept
			r.mu.Unlock()
		}
		if picked || values != nil || base != nil || seated {
			touched[id] = true
			a.changed(r)
		}
	}
	listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: profile, IncludeArchived: true, IncludeHidden: true, IncludeChildren: true,
		IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
	if err != nil {
		return a.followed(touched, 0), err
	}
	for _, session := range listed {
		if runs[session.GetId()] != nil {
			continue
		}
		if owner := session.GetOwner(); owner != nil && !owner.GetHere() {
			continue
		}
		values, base := carriedOverrides(cfg, sessions.OverridesOf(session), change)
		seats, seated := carriedSeats(seatsOf(session), change)
		if values == nil && base == nil && !seated {
			continue
		}
		_, err := keepCarried(ctx, store, session.GetId(), values, base)
		if err == nil && seated {
			err = store.Update(ctx, session.GetId(), sessions.Change{ModelConfig: map[string]any{seatsKey: seatsValue(seats)}})
		}
		if errors.As(err, new(*sessions.Elsewhere)) {
			continue
		}
		if err != nil {
			return a.followed(touched, 0), err
		}
		touched[session.GetId()] = true
	}
	return append(said, a.followed(touched, a.followWaits(profile, change))...), nil
}

// What the session's settings hold of providers and accounts carried through the change, as the keys to write: of the values chosen for
// it and of its base, each nil when nothing moved
func carriedOverrides(cfg *config.Config, overrides *sessions.Overrides, change provider.Change) (values, base map[string]any) {
	if overrides == nil {
		return nil, nil
	}
	if now, moved := provider.Carry(cfg, overrides.Values, change); moved {
		values = carriedValues(overrides.Values, now)
	}
	if now, moved := provider.Carry(cfg, overrides.Base, change); moved {
		base = carriedValues(overrides.Base, now)
	}
	return values, base
}

// Writes what was carried of the session's settings, the values chosen for it and its base each in one change. What the store keeps after.
// A base that lost its provider has it fixed again at the session's next turn
func keepCarried(ctx context.Context, store sessions.Store, id string, values, base map[string]any) (*sessions.Overrides, error) {
	var kept *sessions.Overrides
	var err error
	if values != nil {
		if kept, err = store.Configure(ctx, id, values, nil, false); err != nil {
			return nil, err
		}
	}
	if base != nil {
		if kept, err = store.Configure(ctx, id, base, nil, true); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// The keys to write for settings carried from what they were to what they are: those changed or added with their values, those gone as
// nil, which lets go of them
func carriedValues(was, now map[string]any) map[string]any {
	out := map[string]any{}
	for key := range was {
		if _, kept := now[key]; !kept {
			out[key] = nil
		}
	}
	for key, value := range now {
		out[key] = value
	}
	return out
}

// Retries the sessions of the profile armed for an account to reset, in step with the change of its provider: those of a provider or
// account removed dropped, those of a renamed one carried over. How many were dropped
func (a *Agent) followWaits(profile string, change provider.Change) int {
	var dropped []string
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		var kept []armedWait
		for _, w := range waits {
			mine := w.Provider == change.Provider && (change.Account == "" || w.Account == change.Account)
			switch {
			case !mine:
				kept = append(kept, w)
			case change.To == "":
				dropped = append(dropped, w.Session)
			case change.Account == "":
				w.Provider = change.To
				kept = append(kept, w)
			default:
				w.Account = change.To
				kept = append(kept, w)
			}
		}
		return kept
	})
	for _, id := range dropped {
		a.waits.mu.Lock()
		timer := a.waits.timers[id]
		delete(a.waits.timers, id)
		a.waits.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
	}
	return len(dropped)
}

// Phrases of what following a change touched: the sessions, and the retries dropped
func (a *Agent) followed(touched map[string]bool, dropped int) []string {
	var said []string
	if len(touched) > 0 {
		said = append(said, strs.Count(len(touched), "session"))
	}
	switch {
	case dropped == 1:
		said = append(said, "a wait for an account to reset")
	case dropped > 1:
		said = append(said, strs.Count(dropped, "wait")+" for accounts to reset")
	}
	return slices.Clip(said)
}
