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

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What became of events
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

// How long an event's id is remembered, so the same event sent again runs once
const remembered = time.Hour

// How long a change waits for another icebath to let go of the lock of a file of webhooks
const lockWait = 10 * time.Second

// One event received, as the list of deliveries shows it
type Received struct {
	// Entry of the list, which what becomes of the event changes
	Entry string `json:"entry"`
	// Id the sender gave the event
	ID     string    `json:"id"`
	Hook   string    `json:"hook"`
	Event  string    `json:"event"`
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Reason string    `json:"reason,omitempty"`
	Run    string    `json:"run,omitempty"`
	Code   int       `json:"code"`
	// Scheme of the signature that proved it, a name of pkg/hooksig, empty for an event no signature proved; and that it was signed with
	// the secret before the webhook's last rotation
	Scheme   string `json:"scheme,omitempty"`
	Previous bool   `json:"previous,omitempty"`
}

// Whether the event counts as one the webhook took: not refused, and not one whose run never started
func (r Received) took() bool {
	return r.Status != statusRefused && r.Status != statusFailed && r.Status != statusDuplicate
}

// The events the profile of the settings received lately, kept in webhooks/deliveries.json of its folder, newest last, each change made
// under a lock of the file so the icebaths of this computer never lose each other's
type journal struct {
	cfg *config.Config
}

func journalOf(cfg *config.Config) journal { return journal{cfg: cfg} }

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
		return nil, fmt.Errorf("The list of events %s can't be read: %v.", j.path(), err)
	}
	return out, nil
}

// Changes the events under the lock of the file, the oldest let go past the number kept
func (j journal) change(ctx context.Context, change func(all []Received) []Received) error {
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

// Why the event can't be taken: the webhook took its most events this minute, or the same event came within the hour; else it is kept as
// received, and the entry it was kept under is what becomes of it from now on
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
			received.Status, received.Reason = statusDuplicate, "The same event came before, so it ran once."
		case minute >= limit:
			status = statusRefused
			received.Status, received.Reason = statusRefused, "The webhook took its most events for this minute."
		}
		return append(all, received)
	})
	return received.Entry, status, err
}

// Keeps an event that was never taken, such as one refused for its signature
func (j journal) add(ctx context.Context, received Received) {
	received.Entry = strs.Random(8)
	if err := j.change(ctx, func(all []Received) []Received { return append(all, received) }); err != nil {
		log.Warn().Str("webhook", received.Hook).Err(err).Msg("An event of a webhook could not be kept")
	}
}

// Changes the event kept under the entry, such as once its run started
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
		log.Warn().Err(err).Msg("What became of an event of a webhook could not be kept")
	}
}

// Events of the profile, newest first, those of one webhook when named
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

// The events the profile's webhooks received lately, newest first, those of one webhook when named: what the doctor and Status read of the
// signatures that proved them
func (s *Service) Events(cfg *config.Config, hook string) ([]Received, error) {
	return journalOf(cfg).list(hook)
}

// Lets go of what is kept of a webhook removed
func (j journal) forget(ctx context.Context, hook string) error {
	return j.change(ctx, func(all []Received) []Received {
		return slices.DeleteFunc(all, func(r Received) bool { return r.Hook == hook })
	})
}

// Moves what is kept of a webhook to its new name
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
