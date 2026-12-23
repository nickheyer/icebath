package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Event delivery statuses.
const (
	statusReceived  = "received"
	statusAccepted  = "accepted"
	statusDelivered = "delivered"
	statusCoalesced = "coalesced"
	statusIgnored   = "ignored"
	statusDuplicate = "duplicate"
	statusRefused   = "refused"
	statusFailed    = "failed"
)

// remembered is the deduplication window for event IDs.
const remembered = time.Hour

// lockWait caps how long file-lock acquisition waits for another process.
const lockWait = 10 * time.Second

// Received records a single webhook delivery attempt.
type Received struct {
	// Unique journal entry ID updated as processing progresses.
	Entry string `json:"entry"`
	// Delivery ID provided by the sender.
	ID     string    `json:"id"`
	Hook   string    `json:"hook"`
	Event  string    `json:"event"`
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Reason string    `json:"reason,omitempty"`
	Run    string    `json:"run,omitempty"`
	Code   int       `json:"code"`
	// Signature scheme from pkg/hooksig that verified this event, and whether it used the previous secret.
	Scheme   string `json:"scheme,omitempty"`
	Previous bool   `json:"previous,omitempty"`
}

// took reports whether the event counted toward rate limits and deduplication.
func (r Received) took() bool {
	return r.Status != statusRefused && r.Status != statusFailed && r.Status != statusDuplicate
}

// journal persists recent webhook deliveries in webhooks/deliveries.json under a file lock, and tells a watch of the deliveries after
// each write.
type journal struct {
	cfg *config.Config
	// Carrier each write raises hooks.ChangedWebhookDeliveries on, nil when nothing listens
	changes *hooks.Changes
}

// journal returns the delivery journal of cfg's profile, whose writes raise a change on the carrier the service was handed.
func (s *Service) journal(cfg *config.Config) journal { return journal{cfg: cfg, changes: s.changes} }

// path returns the file the journal is kept in.
func (j journal) path() string { return filepath.Join(folder(j.cfg), "deliveries.json") }

func (j journal) read() ([]Received, error) {
	data, err := os.ReadFile(j.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Received
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("The delivery journal %s cannot be read: %v.", j.path(), err)
	}
	return out, nil
}

// change updates the delivery journal under the file lock, trims entries beyond the configured limit, and tells a watch of the
// deliveries once the journal is written.
func (j journal) change(ctx context.Context, change func(all []Received) []Received) error {
	if err := j.write(ctx, change); err != nil {
		return err
	}
	j.changes.Raise(hooks.Change{Topic: hooks.ChangedWebhookDeliveries, Profile: j.cfg.Profile()})
	return nil
}

// write is change without the signal: it reads, changes and saves the journal under its file lock.
func (j journal) write(ctx context.Context, change func(all []Received) []Received) error {
	release, err := fsx.Lock(ctx, filepath.Join(folder(j.cfg), ".deliveries.lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	all, err := j.read()
	if err != nil {
		return err
	}
	all = change(all)
	if kept := j.cfg.GetInt(webhooksconfig.Kept); len(all) > kept {
		all = all[len(all)-kept:]
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(j.path(), append(data, '\n'), 0o600)
}

// admit records a newly received event or rejects it if it is a duplicate or exceeds the per-minute rate limit.
func (j journal) admit(ctx context.Context, received Received, limit int) (string, string, error) {
	received.Entry, received.Status = strs.Random(8), statusReceived
	status := ""
	err := j.change(ctx, func(all []Received) []Received {
		minute := 0
		for _, r := range all {
			if r.Hook != received.Hook || !r.took() {
				continue
			}
			if r.ID == received.ID && time.Since(r.At) < remembered {
				status = statusDuplicate
			}
			if time.Since(r.At) < time.Minute {
				minute++
			}
		}
		switch {
		case status == statusDuplicate:
			received.Status, received.Reason = statusDuplicate, "Duplicate event already processed."
		case minute >= limit:
			status = statusRefused
			received.Status, received.Reason = statusRefused, "Webhook per-minute rate limit exceeded."
		}
		return append(all, received)
	})
	return received.Entry, status, err
}

// add appends a rejected or unaccepted event to the journal.
func (j journal) add(ctx context.Context, received Received) {
	received.Entry = strs.Random(8)
	if err := j.change(ctx, func(all []Received) []Received { return append(all, received) }); err != nil {
		log.Warn().Str("webhook", received.Hook).Err(err).Msg("Failed to save webhook delivery event")
	}
}

// find returns the newest journal entry matching entry, or false if none exists or the journal cannot be read.
func (j journal) find(entry string) (Received, bool) {
	all, err := j.read()
	if err != nil || entry == "" {
		return Received{}, false
	}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Entry == entry {
			return all[i], true
		}
	}
	return Received{}, false
}

// update modifies a journal entry in place.
func (j journal) update(ctx context.Context, entry string, change func(*Received)) {
	err := j.change(ctx, func(all []Received) []Received {
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].Entry == entry {
				change(&all[i])
				break
			}
		}
		return all
	})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to update webhook delivery outcome")
	}
}

// list returns recent events newest first, optionally filtered by hook name.
func (j journal) list(hook string) ([]Received, error) {
	all, err := j.read()
	if err != nil {
		return nil, err
	}
	if hook != "" {
		all = slices.DeleteFunc(all, func(r Received) bool { return r.Hook != hook })
	}
	slices.Reverse(all)
	return all, nil
}

// Events returns recent deliveries for the profile, newest first, optionally filtered by hook name.
func (s *Service) Events(cfg *config.Config, hook string) ([]Received, error) {
	return s.journal(cfg).list(hook)
}

// forget deletes all journal entries for a removed webhook.
func (j journal) forget(ctx context.Context, hook string) error {
	return j.change(ctx, func(all []Received) []Received {
		return slices.DeleteFunc(all, func(r Received) bool { return r.Hook == hook })
	})
}

// rename updates the hook name across all journal entries.
func (j journal) rename(ctx context.Context, old, renamed string) error {
	return j.change(ctx, func(all []Received) []Received {
		for i := range all {
			if all[i].Hook == old {
				all[i].Hook = renamed
			}
		}
		return all
	})
}
