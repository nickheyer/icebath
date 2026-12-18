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

// Follow updates session overrides, seats, and retry timers in response to a provider or account change, returning a summary of updated items.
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
		// Update active account seats alongside settings.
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

// carriedOverrides computes updated override and base maps for a provider or account change.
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

// keepCarried persists updated session overrides and base settings to the store.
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

// carriedValues diffs old and new settings maps, setting removed keys to nil.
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

// followWaits updates or drops armed account-reset retry timers for the changed provider or account.
func (a *Agent) followWaits(profile string, change provider.Change) int {
	var dropped []string
	var renamed []armedWait
	self := a.processKey()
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
				if w.Owner == self {
					renamed = append(renamed, w)
				}
				kept = append(kept, w)
			default:
				w.Account = change.To
				if w.Owner == self {
					renamed = append(renamed, w)
				}
				kept = append(kept, w)
			}
		}
		return kept
	})
	for _, id := range dropped {
		a.waits.mu.Lock()
		armed := a.waits.timers[id]
		delete(a.waits.timers, id)
		delete(a.waits.tokens, id)
		a.waits.mu.Unlock()
		if armed != nil {
			armed.timer.Stop()
		}
	}
	for _, w := range renamed {
		if a.waits.armed(w.Session) {
			a.arm(w)
		}
	}
	return len(dropped)
}

// followed formats counts of updated sessions and dropped account-reset timers.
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
