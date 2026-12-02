package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A write of the memory tool held for the user: one target and its operations, each destructive one pinned to the entry it was picked
// against
type Staged struct {
	ID     string
	Target string
	Ops    []Op
	// Who asked for it: the agent, or a review the user did not ask for
	Origin string
	// Session it was asked in, whose outside service hears of it once approved
	Session string
	Created time.Time
}

// Origins of a staged write, as the queue of writes held for approval names them
const (
	OriginAgent  = pending.Foreground
	OriginReview = pending.Review
)

// Writes waiting for the user of one profile: the memory writes of the profile's queue of writes held for approval, which the skills
// share, each a record of pending/memory in alpha's shape, those held longer than the settings keep them dropped as they are read
type Pending struct {
	queue  pending.Queue
	expiry time.Duration
}

// Payload of a held memory write
type stagedPayload struct {
	Target     string `json:"target"`
	Operations []Op   `json:"operations"`
}

// Writes waiting for the user of the profile of the settings
func PendingOf(cfg *config.Config) *Pending {
	return StoreOf(cfg).Pending()
}

// Writes waiting for the user of the store's profile
func (s *Store) Pending() *Pending {
	return &Pending{queue: pending.Of(filepath.Dir(s.Dir), pending.Memory), expiry: s.PendingExpiry}
}

// Drops the writes held longer than the settings keep them
func (p *Pending) expire(ctx context.Context) {
	gone, err := p.queue.Expire(ctx, p.expiry, time.Now())
	if err != nil {
		log.Debug().Err(err).Msg("memory: the writes held for the user could not be pruned")
	}
	for _, r := range gone {
		log.Info().Str("id", r.ID).Str("summary", r.Summary).Msg("memory: a write held for the user expired unanswered")
	}
}

// The write a record holds
func stagedOf(r pending.Record) (Staged, error) {
	var payload stagedPayload
	if err := json.Unmarshal(r.Payload, &payload); err != nil {
		return Staged{}, fmt.Errorf("The held write %s can't be read: %w", r.ID, err)
	}
	return Staged{ID: r.ID, Target: payload.Target, Ops: payload.Operations, Origin: r.Origin, Session: r.Session, Created: r.Created()}, nil
}

// Writes waiting, oldest first; a record that can't be read as a memory write is left out
func (p *Pending) List() ([]Staged, error) {
	p.expire(context.Background())
	records, _, err := p.queue.List()
	if err != nil {
		return nil, err
	}
	out := make([]Staged, 0, len(records))
	for _, r := range records {
		staged, err := stagedOf(r)
		if err != nil {
			log.Debug().Err(err).Msg("memory: a held write was left out")
			continue
		}
		out = append(out, staged)
	}
	return out, nil
}

// Notes that a person read the writes waiting now, which Doctor reads: a write nobody looked at for a week is worth a word there
func (p *Pending) Look() error {
	return p.queue.Look(time.Now())
}

// One line of what the write does, as the queue keeps it and a list of the writes waiting says it
func (s Staged) Summary() string { return summary(s) }

func summary(write Staged) string {
	if len(write.Ops) == 1 {
		before, after := write.Ops[0].Change()
		switch {
		case before == "":
			return "Add to " + Title(write.Target) + ": " + strs.Clip(strs.Line(after), 80)
		case after == "":
			return "Remove from " + Title(write.Target) + ": " + strs.Clip(strs.Line(before), 80)
		}
		return "Change in " + Title(write.Target) + ": " + strs.Clip(strs.Line(before), 80)
	}
	return strs.Count(len(write.Ops), "change") + " to " + Title(write.Target)
}

// Holds the write for the user, with why nobody could approve it where it was made, answering it with its id
func (p *Pending) Stage(ctx context.Context, write Staged, reason string) (Staged, error) {
	payload, err := json.Marshal(stagedPayload{Target: write.Target, Operations: write.Ops})
	if err != nil {
		return Staged{}, err
	}
	action := "batch"
	if len(write.Ops) == 1 {
		action = write.Ops[0].Action
	}
	held, err := p.queue.Stage(ctx, pending.Record{Subsystem: pending.Memory, Action: action, Summary: summary(write), Origin: write.Origin,
		Payload: payload, Session: write.Session, Reason: reason, Target: write.Target})
	if err != nil {
		return Staged{}, err
	}
	write.ID, write.Origin, write.Created = held.ID, held.Origin, held.Created()
	return write, nil
}

// What the person is told once a change to the notes waits for them, the same each time so it is told once while it waits to be shown
const heldNotice = "Changes to the agent's notes wait for your approval. Review them on the Memory screen (/memory pending)."

// Holds the write for the user of the profile of the settings, with why nobody could approve it where it was made, and tells them once in
// the sessions of the profile, where they look next
func (m *Memory) Hold(ctx context.Context, cfg *config.Config, write Staged, reason string) (Staged, error) {
	staged, err := PendingOf(cfg).Stage(ctx, write, reason)
	if err == nil && m.sessions != nil {
		m.sessions.TellIn(cfg.Profile(), heldNotice)
	}
	return staged, err
}

// Error of a staged write that is gone
var ErrNoStaged = errors.New("That change is no longer waiting.")

// Error of a staged write whose file was turned off since
var ErrOff = errors.New("Writes to that file are off.")

// Applies the staged write of the id to the store, keeping it waiting when it can't be applied, such as an entry changed since; the result
// says what the change came to. The queue stays locked while it is applied, so the write is taken out only once it went, and no other
// icebath sees it gone meanwhile or applies it twice
func (m *Memory) Approve(ctx context.Context, cfg *config.Config, id string) (Result, error) {
	store := StoreOf(cfg)
	queue := store.Pending()
	queue.expire(ctx)
	var write Staged
	var result Result
	// Not applied, which keeps the write waiting while it says why
	refused := errors.New("not applied")
	err := queue.queue.Take(ctx, id, func(r pending.Record) error {
		var err error
		if write, err = stagedOf(r); err != nil {
			return err
		}
		if !store.Enabled(write.Target) {
			return ErrOff
		}
		if result, err = store.Apply(ctx, write.Target, write.Ops); err != nil {
			return err
		}
		if !result.OK() {
			return refused
		}
		return nil
	})
	switch {
	case errors.Is(err, pending.ErrGone):
		return Result{}, ErrNoStaged
	case errors.Is(err, refused):
		return result, nil
	case err != nil:
		return Result{}, err
	}
	m.Mirror(ctx, cfg, write.Session, write.Target, write.Ops)
	return result, nil
}

// Drops the staged write of the id
func (m *Memory) Reject(ctx context.Context, cfg *config.Config, id string) error {
	err := PendingOf(cfg).queue.Discard(ctx, id)
	if errors.Is(err, pending.ErrGone) {
		return ErrNoStaged
	}
	return err
}
