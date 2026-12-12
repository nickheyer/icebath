package memory

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills/pending"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Staged represents a pending note write waiting for user approval.
type Staged struct {
	ID     string
	Target string
	Ops    []Op
	// Origin identifies the source of the write: foreground agent or background review.
	Origin string
	// Session is the originating session ID, used to mirror approved writes to external services.
	Session string
	// Source identifies the originating platform (e.g., cron or telegram), or "" if unknown.
	Source  string
	Created time.Time
}

// Origins for staged writes in the approval queue.
const (
	OriginAgent  = pending.Foreground
	OriginReview = pending.Review
)

// Pending manages a profile's queued memory writes and expires stale entries on read.
type Pending struct {
	queue  pending.Queue
	expiry time.Duration
}

// stagedPayload is the JSON payload stored for a pending memory write.
type stagedPayload struct {
	Target     string `json:"target"`
	Operations []Op   `json:"operations"`
}

// PendingOf returns the Pending queue for cfg's profile.
func PendingOf(cfg *config.Config) *Pending {
	return storeOf(cfg).Pending()
}

// Pending returns the Pending queue for this store's profile.
func (s *Store) Pending() *Pending {
	return &Pending{queue: pending.Of(filepath.Dir(s.Dir), pending.Memory), expiry: s.PendingExpiry}
}

// expire prunes staged writes older than the configured expiration duration.
func (p *Pending) expire(ctx context.Context) {
	gone, err := p.queue.Expire(ctx, p.expiry, time.Now())
	if err != nil {
		log.Debug().Err(err).Msg("memory: failed to prune expired pending writes")
	}
	for _, r := range gone {
		log.Info().Str("id", r.ID).Str("summary", r.Summary).Msg("memory: expired unanswered pending write")
	}
}

// stagedOf decodes a Staged write from a pending queue record.
func stagedOf(r pending.Record) (Staged, error) {
	var payload stagedPayload
	if err := json.Unmarshal(r.Payload, &payload); err != nil {
		return Staged{}, fmt.Errorf("cannot read pending write %s: %w", r.ID, err)
	}
	return Staged{ID: r.ID, Target: payload.Target, Ops: payload.Operations, Origin: r.Origin, Session: r.Session, Source: r.Source,
		Created: r.Created()}, nil
}

// Dir returns the directory containing pending write JSON files.
func (p *Pending) Dir() string {
	return p.queue.Dir
}

// List returns pending writes in chronological order, skipping unreadable records.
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
			log.Debug().Err(err).Msg("memory: skipped unreadable pending write")
			continue
		}
		out = append(out, staged)
	}
	return out, nil
}

// Look records that the user viewed pending writes so Doctor can flag stale unreviewed items.
func (p *Pending) Look() error {
	return p.queue.Look(time.Now())
}

// Summary returns a single-line description of write, showing the full entry selected by each operation.
func (s Staged) Summary() string { return summary(s) }

func summary(write Staged) string {
	if len(write.Ops) == 1 {
		before, after := write.Ops[0].Change()
		switch {
		case before == "":
			return "Add to " + Title(write.Target) + ": " + strs.Line(after)
		case after == "":
			return "Remove from " + Title(write.Target) + ": " + strs.Line(before)
		}
		return "Change in " + Title(write.Target) + ": " + strs.Line(before)
	}
	changes := make([]string, len(write.Ops))
	for i, op := range write.Ops {
		before, after := op.Change()
		picked := strs.Line(cmp.Or(before, op.Old))
		switch op.Action {
		case OpAdd:
			changes[i] = "add “" + strs.Line(after) + "”"
		case OpRemove:
			changes[i] = "remove “" + picked + "”"
		default:
			changes[i] = "change “" + picked + "” to “" + strs.Line(after) + "”"
		}
	}
	return strs.Count(len(write.Ops), "change") + " to " + Title(write.Target) + ": " + strings.Join(changes, "; ")
}

// Stage writes a pending memory change to the approval queue and returns it with its assigned ID.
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
		Payload: payload, Session: write.Session, Source: write.Source, Reason: reason, Target: write.Target})
	if err != nil {
		return Staged{}, err
	}
	write.ID, write.Origin, write.Created = held.ID, held.Origin, held.Created()
	return write, nil
}

// heldNotice is shown once per profile session when memory writes are waiting for approval.
const heldNotice = "Pending changes to the agent's notes await your approval. Review them on the Memory screen (/memory pending)."

// Hold stages a memory write for approval and posts a notice to active sessions in the profile.
func (m *Memory) Hold(ctx context.Context, cfg *config.Config, write Staged, reason string) (Staged, error) {
	staged, err := m.StoreOf(cfg).Pending().Stage(ctx, write, reason)
	if err == nil && m.sessions != nil {
		m.sessions.TellIn(cfg.Profile(), heldNotice)
	}
	return staged, err
}

// ErrNoStaged is returned when the requested pending write ID does not exist.
var ErrNoStaged = errors.New("That change is no longer pending.")

// ErrOff is returned when writes to the staged change's target file are disabled.
var ErrOff = errors.New("Writes to that file are disabled.")

// Approve applies the staged write for id under the queue lock, keeping it pending if application fails.
func (m *Memory) Approve(ctx context.Context, cfg *config.Config, id string) (Result, error) {
	store := m.StoreOf(cfg)
	queue := store.Pending()
	queue.expire(ctx)
	var write Staged
	var result Result
	// refused keeps the staged write in the queue when Store.Apply rejects the change.
	refused := errors.New("not applied")
	// damaged marks a corrupt or unparseable pending record.
	damaged := errors.New("not readable")
	err := queue.queue.Take(ctx, id, func(r pending.Record) error {
		var err error
		if write, err = stagedOf(r); err != nil {
			return damaged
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
	case errors.Is(err, damaged) || unreadable(err):
		return Result{}, fmt.Errorf("Pending change %s cannot be read and was not applied. Reject it to discard.", id)
	case err != nil:
		return Result{}, err
	}
	m.Mirror(ctx, cfg, write.Session, write.Target, write.Ops)
	return result, nil
}

// unreadable reports whether err indicates malformed pending record JSON or payload data.
func unreadable(err error) bool {
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	return errors.As(err, &syntax) || errors.As(err, &shape) || errors.Is(err, pending.ErrPayload)
}

// Reject discards the staged write for id from the pending queue.
func (m *Memory) Reject(ctx context.Context, cfg *config.Config, id string) error {
	err := m.StoreOf(cfg).Pending().queue.Discard(ctx, id)
	if errors.Is(err, pending.ErrGone) {
		return ErrNoStaged
	}
	return err
}
