package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why a profile can't start on a model of the provider named, empty when it can: the provider is none the profile has, nor a kind a plugin
// sets up
func (a *Agent) Pinnable(settings *config.Config, name string) string {
	if _, ok := a.provider(settings, name); ok {
		return ""
	}
	return fmt.Sprintf("The model was not set because the profile has no provider named %s. Add it in /providers, then pick the model on the profile's Agent page.", name)
}

// A reply being written in a session of the profile this process runs holds the profile's folder in place until it ends: why, naming the
// sessions, empty when none is. Idle sessions of the profile are let go of by Stop
func (a *Agent) Holds(profile string) string {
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

// The agent keeps nothing of a deleted profile that its sessions, which the session store deletes, do not take with them. Its runs of
// the profile were let go of by Stop
func (a *Agent) DeleteProfile(profile string) error {
	return a.StopProfile(profile)
}

// Lets go of every session of the profile this process runs before the profile's folder moves, goes or is written over: their replies
// stop, nothing of them ends, and whatever writes one next takes it on the profile as it then stands
func (a *Agent) StopProfile(profile string) error {
	waiting, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), stopGrace)
	defer cancel()
	// A session of the profile being taken as the act began is among the runs, or refused, before the runs are let go of
	for {
		a.mu.Lock()
		taking := a.life.taking[profile]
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
	// The turns stopped have ended before this process says it stopped its work, so none writes once the folder moves
	for _, id := range stopped {
		if err := a.life.gates.idle(waiting, id); err != nil {
			return fmt.Errorf("A reply in the profile %s did not stop in time.", profile)
		}
	}
	// Each session is given up in the store too, so the process that moves or removes the profile finds none of them owned here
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

// Runs of a renamed profile's sessions go on under its new name, as the store moved the sessions there. Moving what moved already is no
// failure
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
	// The background delegations of its sessions are listed under its new name: the units this process runs write their rows there, and
	// the ledger moves whatever a process wrote under the old name after the store moved the rows with the sessions
	if a.async == nil {
		return nil, nil
	}
	a.async.rename(old, renamed)
	failed := fmt.Errorf("The background subagents of the profile %s could not follow it to %s. They follow at the next start.", old, renamed)
	store, err := a.store()
	if err != nil {
		log.Warn().Str("profile", old).Err(err).Msg("The background delegation ledger could not be opened for a renamed profile")
		return nil, failed
	}
	if _, err := store.Coordination().MoveDelegations(context.WithoutCancel(a.ctx), old, renamed); err != nil {
		log.Warn().Str("profile", old).Err(err).Msg("The background delegations of a renamed profile could not move")
		return nil, failed
	}
	return nil, nil
}
