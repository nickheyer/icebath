package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Pinnable returns an error message if name is not a configured provider in settings.
func (a *Agent) Pinnable(settings *config.Config, name string) string {
	if _, ok := a.provider(settings, name); ok {
		return ""
	}
	return fmt.Sprintf("The model was not set because the profile has no provider named %s. Add it in /providers, then pick the model on the profile's Agent page.", name)
}

// Holds returns an error message if any session in profile currently has an active turn.
func (a *Agent) Holds(profile string) string {
	// A session still being taken holds the profile: an exit or a rename in the middle would cut its start.
	a.mu.Lock()
	var taking int
	if a.life != nil {
		taking = a.life.taking[profile]
	}
	a.mu.Unlock()
	if taking > 0 {
		return fmt.Sprintf("A session is opening on the profile %s. Wait a moment, then try again.", profile)
	}
	var writing []string
	for _, r := range a.held() {
		r.mu.Lock()
		busy := r.profile == profile && r.busy
		r.mu.Unlock()
		if busy {
			writing = append(writing, a.named(r, "a session"))
		}
	}
	if len(writing) == 0 {
		return ""
	}
	return fmt.Sprintf("A reply is running in %s on the profile %s. Wait for it to finish, or stop it, before you rename or delete the profile.",
		strs.And(writing), profile)
}

// Pending returns the work of profile that starts a turn later, empty when none: a background delegation still running, or a notice
// queued in an idle session, such as a delegation result or a finished background command, that starts the session's next turn. A
// notice held back for a person to send, or queued in a session someone holds, starts nothing by itself and is not counted.
func (a *Agent) Pending(profile string) string {
	if live := a.async.liveIn(profile); live > 0 {
		return fmt.Sprintf("background delegations of the profile %s still run (%s)", profile, strs.Count(live, "unit"))
	}
	for _, r := range a.held() {
		r.mu.Lock()
		waits := r.profile == profile && !r.busy && slices.ContainsFunc(r.queue, func(q queued) bool { return q.notice && r.goes(q) })
		r.mu.Unlock()
		if waits {
			return fmt.Sprintf("A notice waits to start a reply in %s on the profile %s", a.named(r, "a session"), profile)
		}
	}
	return ""
}

// DeleteProfile stops all active runs for profile before deletion.
func (a *Agent) DeleteProfile(profile string) error {
	return a.StopProfile(profile)
}

// StopProfile closes and releases all locally active runs for profile before profile directory changes.
func (a *Agent) StopProfile(profile string) error {
	waiting, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), stopGrace)
	defer cancel()
	// Wait for any in-flight session openings for this profile to finish.
	for {
		a.mu.Lock()
		var taking int
		if a.life != nil {
			taking = a.life.taking[profile]
		}
		a.mu.Unlock()
		if taking == 0 {
			break
		}
		select {
		case <-waiting.Done():
			return fmt.Errorf("A session in the profile %s was still being opened.", profile)
		case <-time.After(25 * time.Millisecond):
		}
	}
	var stopped []string
	for _, r := range a.held() {
		if r.profileName() == profile {
			a.close(r, "")
			stopped = append(stopped, r.sessionID())
		}
	}
	// Wait for active turns on stopped sessions to finish.
	life := a.ensureLife()
	for _, id := range stopped {
		if err := life.gates.idle(waiting, id); err != nil {
			return fmt.Errorf("A reply in the profile %s did not stop in time.", profile)
		}
	}
	// Wait for session ownership to be released in the store.
	store, err := a.store()
	if err != nil {
		return err
	}
	for _, id := range stopped {
		for {
			session, err := store.Get(waiting, id)
			if errors.Is(err, sessions.ErrNotFound) || err == nil && !session.GetOwner().GetHere() {
				break
			}
			select {
			case <-waiting.Done():
				return fmt.Errorf("A session in the profile %s was not released in time.", profile)
			case <-time.After(25 * time.Millisecond):
			}
		}
	}
	return nil
}

// Move updates active runs and background delegations when a profile is renamed from old to renamed.
func (a *Agent) Move(old, renamed string) ([]string, error) {
	a.mu.Lock()
	runs := make([]*run, 0, len(a.runs))
	for _, r := range a.runs {
		runs = append(runs, r)
	}
	a.mu.Unlock()
	for _, r := range runs {
		r.mu.Lock()
		moved := r.profile == old
		if moved {
			r.profile = renamed
		}
		r.mu.Unlock()
		if moved {
			a.changed(r)
		}
	}
	// Update active background delegations and migrate ledger rows to the new profile name.
	if a.async == nil {
		return nil, nil
	}
	a.async.rename(old, renamed)
	failed := fmt.Errorf("Background subagents for profile %s could not be migrated to %s; they will migrate on next startup.", old, renamed)
	store, err := a.store()
	if err != nil {
		log.Warn().Str("profile", old).Err(err).Msg("Failed to open delegation ledger for renamed profile")
		return nil, failed
	}
	if _, err := store.Coordination().MoveDelegations(context.WithoutCancel(a.ctx), old, renamed); err != nil {
		log.Warn().Str("profile", old).Err(err).Msg("Failed to migrate background delegations for renamed profile")
		return nil, failed
	}
	return nil, nil
}
