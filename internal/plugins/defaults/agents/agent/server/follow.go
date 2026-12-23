package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Follow updates session overrides, stored picks, seats, held queues, and retry timers in response to a provider or account change,
// returning a summary of updated items. A failure on one session leaves every other session to follow, and all failures are joined.
func (a *Agent) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	var said []string
	store, err := a.store()
	if err != nil {
		return said, err
	}
	profile := cfg.Profile()
	var instance provider.Instance
	if change.To != "" {
		if target := change.Provider; change.Account == "" {
			instance, _ = a.providers.Instance(cfg, change.To)
		} else {
			instance, _ = a.providers.Instance(cfg, target)
		}
	}
	touched := map[string]bool{}
	var failed []error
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
		reading := r.reading
		r.mu.Unlock()
		// Update active account seats alongside settings.
		seated, err := r.seat.Follow(change)
		if err != nil {
			failed = append(failed, err)
		}
		moved := false
		if !reading {
			moved, err = followRoute(ctx, store, r.sessionID(), change)
			if err != nil && !errors.As(err, new(*sessions.Elsewhere)) {
				failed = append(failed, err)
			}
			if moved {
				r.mu.Lock()
				r.life.route = ""
				r.mu.Unlock()
			}
		}
		carried := false
		if !reading && (values != nil || base != nil) {
			kept, err := keepCarried(ctx, store, id, values, base)
			if err != nil {
				failed = append(failed, err)
			} else {
				carried = true
				r.mu.Lock()
				r.overrides = kept
				r.mu.Unlock()
			}
		}
		// Update or release any queue held on the changed provider after store and override updates have landed, so a kicked turn
		// reads the updated route and overrides.
		r.mu.Lock()
		heldChanged, kick := followHoldState(r, change, instance)
		r.mu.Unlock()
		if kick {
			if err := a.kick(r); err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not send the messages a removed provider held")
			}
		}
		if picked || moved || carried || seated || heldChanged {
			touched[id] = true
			a.changed(r)
		}
	}
	listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: profile, IncludeArchived: true, IncludeHidden: true, IncludeChildren: true,
		IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
	if err != nil {
		failed = append(failed, err)
		return append(said, a.followed(touched, a.followWaits(profile, change))...), errors.Join(failed...)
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
		patch, billed := followedRoute(session, change)
		if values == nil && base == nil && !seated && patch == nil && billed == nil {
			continue
		}
		var sessionErrs []error
		moved := false
		if patch != nil || billed != nil {
			routeMoved, err := followRoute(ctx, store, session.GetId(), change)
			if err != nil {
				if errors.As(err, new(*sessions.Elsewhere)) {
					continue
				}
				sessionErrs = append(sessionErrs, err)
			} else {
				moved = routeMoved
			}
		}
		if values != nil || base != nil {
			if _, err := keepCarried(ctx, store, session.GetId(), values, base); err != nil {
				if errors.As(err, new(*sessions.Elsewhere)) {
					continue
				}
				sessionErrs = append(sessionErrs, err)
			} else {
				moved = true
			}
		}
		if seated {
			if err := store.Update(ctx, session.GetId(), sessions.Change{ModelConfig: map[string]any{seatsKey: seatsValue(seats)}}); err != nil {
				if errors.As(err, new(*sessions.Elsewhere)) {
					continue
				}
				sessionErrs = append(sessionErrs, err)
			} else {
				moved = true
			}
		}
		failed = append(failed, sessionErrs...)
		if moved {
			touched[session.GetId()] = true
		}
	}
	return append(said, a.followed(touched, a.followWaits(profile, change))...), errors.Join(failed...)
}

// followHoldState updates a run's held-queue and rate-limit state under r.mu, returning whether anything changed and whether the caller
// should kick the run after releasing r.mu.
func followHoldState(r *run, change provider.Change, instance provider.Instance) (changed, kick bool) {
	held := r.heldOn == change.Provider
	limit := r.limit
	exhausted := limit != nil && limit.GetProvider() == change.Provider
	switch {
	case change.Account == "" && change.To != "":
		if held {
			r.heldOn, changed = change.To, true
		}
		if rest, ok := strings.CutPrefix(r.exhausted, change.Provider+":"); ok {
			r.exhausted, changed = change.To+":"+rest, true
		}
		if exhausted {
			moved := proto.CloneOf(limit)
			moved.Provider = change.To
			if instance.ID == change.To {
				moved.ProviderTitle = instance.Label()
				if held {
					r.held = accountHeld(moved.GetAccount().GetName(), instance.Label())
				}
			}
			r.limit, changed = moved, true
		}
		if held {
			r.publishQueue()
		}
		return changed, false
	case change.Account != "" && (!exhausted || limit.GetAccount().GetId() != change.Account):
		return false, false
	case change.Account != "" && change.To != "":
		moved := proto.CloneOf(limit)
		moved.Account.Id, moved.Account.Name, moved.ProviderTitle = change.To, accountTitle(instance, change.To), instance.Label()
		if prefix := change.Provider + ":" + change.Account + ":"; strings.HasPrefix(r.exhausted, prefix) {
			r.exhausted = change.Provider + ":" + change.To + ":" + strings.TrimPrefix(r.exhausted, prefix)
		}
		r.limit = moved
		if held {
			r.held = accountHeld(moved.GetAccount().GetName(), moved.GetProviderTitle())
			r.publishQueue()
		}
		return true, false
	}
	if exhausted {
		r.limit, r.exhausted, changed = nil, "", true
	}
	if !held {
		return changed, false
	}
	r.limit, r.exhausted = nil, ""
	r.release()
	return true, true
}

// accountHeld formats the queue-hold reason while an account of provider is exhausted.
func accountHeld(name, provider string) string {
	switch {
	case name != "" && provider != "":
		return "Waiting for " + name + " (" + provider + ") to reset."
	case provider != "":
		return "Waiting for " + provider + " to reset."
	default:
		return "Waiting for the account to reset."
	}
}

// followRoute updates the stored chosen route, model lock, and billed provider of session id at its compression tip.
func followRoute(ctx context.Context, store sessions.Store, id string, change provider.Change) (bool, error) {
	if change.Account != "" || change.Provider == "" {
		return false, nil
	}
	tip, err := store.Tip(ctx, id)
	if err != nil {
		return false, err
	}
	record, err := store.Get(ctx, tip)
	if err != nil {
		return false, err
	}
	patch, billed := followedRoute(record, change)
	if patch == nil && billed == nil {
		return false, nil
	}
	var held map[string]json.RawMessage
	if json.Unmarshal([]byte(record.GetModelConfig()), &held) != nil {
		held = nil
	}
	moved := false
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		seen := held[key]
		keyMoved := false
		written, err := store.UpdateAtTip(ctx, tip, key, func(current json.RawMessage) (any, error) {
			next, changed := followedKey(key, current, seen, change)
			keyMoved = changed
			return next, nil
		})
		if err != nil {
			return moved, err
		}
		if written != "" {
			tip = written
		}
		if keyMoved {
			moved = true
		}
	}
	// A continuation copies the provider of the session it continues, so one published meanwhile takes the new name too.
	for billed != nil {
		current, err := store.Get(ctx, tip)
		if err != nil {
			return moved, err
		}
		if current.GetProvider() == change.Provider {
			if err := store.Update(ctx, tip, sessions.Change{Provider: billed}); err != nil {
				return moved, err
			}
			moved = true
		}
		next, err := store.Tip(ctx, tip)
		if err != nil {
			return moved, err
		}
		if next == tip {
			break
		}
		tip = next
	}
	return moved, nil
}

// followedKey returns the updated value for a stored model-config key and whether it actually changed from current.
func followedKey(key string, current, seen json.RawMessage, change provider.Change) (any, bool) {
	switch {
	case change.To == "":
		if len(current) > 0 && bytes.Equal(current, seen) {
			return nil, true
		}
		return heldAs(current), false
	case key == "provider":
		var named string
		if json.Unmarshal(current, &named) == nil && named == change.Provider {
			return change.To, true
		}
		return heldAs(current), false
	}
	if renamed, ok := renamedIn(current, change); ok {
		return renamed, true
	}
	return heldAs(current), false
}

// heldAs preserves raw JSON as-is for UpdateAtTip when a key is unchanged.
func heldAs(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// followedRoute determines which stored route/provider keys in session need updating for change.
func followedRoute(session *sessionsv1.Session, change provider.Change) (map[string]any, *string) {
	if change.Account != "" || change.Provider == "" {
		return nil, nil
	}
	var held map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &held) != nil {
		held = nil
	}
	patch := map[string]any{}
	if change.To == "" {
		if held[sessions.ChosenRouteKey] == nil && held[sessions.ModelLockKey] == nil {
			return nil, nil
		}
		if _, route := sessions.ResumeRoute(session); route.Provider == nil || *route.Provider != change.Provider {
			return nil, nil
		}
		for _, key := range []string{sessions.ChosenRouteKey, sessions.ModelLockKey} {
			if held[key] != nil {
				patch[key] = nil
			}
		}
		return patch, nil
	}
	for _, key := range []string{sessions.ChosenRouteKey, sessions.ModelLockKey} {
		if renamed, ok := renamedIn(held[key], change); ok {
			patch[key] = renamed
		}
	}
	var named string
	if json.Unmarshal(held["provider"], &named) == nil && named == change.Provider {
		patch["provider"] = change.To
	}
	var billed *string
	if session.GetProvider() == change.Provider {
		billed = &change.To
	}
	if len(patch) == 0 {
		patch = nil
	}
	return patch, billed
}

// renamedIn returns raw, a JSON object that names change.Provider as its provider, naming change.To instead, and false for anything else.
func renamedIn(raw json.RawMessage, change provider.Change) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	var named string
	if json.Unmarshal(fields["provider"], &named) != nil || named != change.Provider {
		return nil, false
	}
	to, err := json.Marshal(change.To)
	if err != nil {
		return nil, false
	}
	fields["provider"] = to
	renamed, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return renamed, true
}

// carriedOverrides computes updated override and base maps for a provider or account change, including agent.model_once and agent.chat_model.
func carriedOverrides(cfg *config.Config, overrides *sessions.Overrides, change provider.Change) (values, base map[string]any) {
	if overrides == nil {
		return nil, nil
	}
	if now, moved := carriedOnce(cfg, overrides.Values, change); moved {
		values = carriedValues(overrides.Values, now)
	}
	if now, moved := carriedOnce(cfg, overrides.Base, change); moved {
		base = carriedValues(overrides.Base, now)
	}
	return values, base
}

// carriedOnce updates session settings via provider.Carry, plus agent.chat_model and agent.model_once.
func carriedOnce(cfg *config.Config, values map[string]any, change provider.Change) (map[string]any, bool) {
	out, changed := provider.Carry(cfg, values, change)
	if out == nil {
		return nil, false
	}
	if routed, ok := out[agentconfig.ChatModel].(string); ok && change.Account == "" && change.To != "" {
		if named, model, cut := strings.Cut(routed, "\n"); cut && named == change.Provider {
			out[agentconfig.ChatModel], changed = change.To+"\n"+model, true
		}
	}
	text, _ := out[agentconfig.ModelOnce].(string)
	kept, ok := reach.Read(text)
	if !ok {
		return out, changed
	}
	followed, moved, ended := onceFollowed(cfg, kept, change)
	switch {
	case ended && kept.Taken:
		restored, _ := provider.Carry(cfg, reach.Kept{Values: kept.Values, Before: followed.Before}.Restore(agentconfig.ModelOnce), change)
		for key, value := range restored {
			if value == nil {
				delete(out, key)
			} else {
				out[key] = value
			}
		}
	case ended:
		delete(out, agentconfig.ModelOnce)
	case moved:
		out[agentconfig.ModelOnce] = followed.String()
	default:
		return out, changed
	}
	return out, true
}

// onceFollowed updates a one-reply model record for change, reporting whether it changed and whether removal ended it.
func onceFollowed(cfg *config.Config, kept reach.Kept, change provider.Change) (reach.Kept, bool, bool) {
	values, picked := provider.Carry(cfg, kept.Values, change)
	before, restored := provider.Carry(cfg, kept.Before, change)
	if change.Account == "" && change.To == "" && picked {
		return reach.Kept{Before: before}, true, true
	}
	if !picked && !restored {
		return kept, false, false
	}
	if picked {
		kept.Values = values
	}
	if restored {
		kept.Before = before
	}
	return kept, true, false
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
