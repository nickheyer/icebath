// Package pending manages queued writes awaiting user approval (for example from unattended reviews, scheduled jobs, or subagents).
// Each pending item is stored as a JSON file in its subsystem directory until approved, revised, rejected, or expired.
package pending

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Subsystems that queue pending writes under the profile pending directory.
const (
	Skills = "skills"
	Memory = "memory"
)

// Write origins: foreground agent, background review, or curator.
const (
	Foreground = "foreground"
	Review     = "background_review"
	Curator    = "curator"
)

// Maximum wait time for the queue lock.
const lockWait = 10 * time.Second

// UTF-8 BOM prefix stripped before decoding JSON records.
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// Record represents a queued write awaiting approval, including session, source, reason, and target metadata.
type Record struct {
	ID        string `json:"id"`
	Subsystem string `json:"subsystem"`
	// Operation performed on the target, such as create, patch, or batch for a skill.
	Action string `json:"action"`
	// Single-line summary of the proposed change.
	Summary string `json:"summary"`
	Origin  string `json:"origin"`
	// Unix timestamp in seconds when the write was queued.
	CreatedAt float64 `json:"created_at"`
	// Raw subsystem payload applied on approval.
	Payload json.RawMessage `json:"payload"`
	// Origin session, source channel (such as cron or telegram), and approval block reason.
	Session string `json:"session,omitempty"`
	Source  string `json:"source,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Target skill or note file used to serialize writes to the same destination.
	Target string `json:"target,omitempty"`
	// Unix timestamp in seconds when a user last revised the write (0 if never).
	RevisedAt float64 `json:"revised_at,omitempty"`
}

// Created returns the time when the record was queued.
func (r Record) Created() time.Time {
	return seconds(r.CreatedAt)
}

func seconds(at float64) time.Time {
	whole := int64(at)
	return time.Unix(whole, int64((at-float64(whole))*1e9))
}

func epoch(at time.Time) float64 {
	return float64(at.UnixNano()) / 1e9
}

// Queue stores pending writes for a single subsystem under a directory lock.
type Queue struct {
	Dir string
}

// Returns the subsystem queue under profileDir.
func Of(profileDir, subsystem string) Queue {
	return Queue{Dir: filepath.Join(profileDir, "pending", subsystem)}
}

// ErrGone reports that the requested write is no longer pending.
var ErrGone = errors.New("This write is no longer pending.")

func (q Queue) path(id string) string {
	return filepath.Join(q.Dir, id+".json")
}

// locked acquires the queue lock while running change.
func (q Queue) locked(ctx context.Context, change func() error) error {
	release, err := fsx.Lock(ctx, filepath.Join(q.Dir, ".lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	return change()
}

// valid reports whether id is safe for a single file inside the queue directory.
func valid(id string) bool {
	return id != "" && strings.Trim(id, "0123456789abcdef") == ""
}

// ErrPayload reports that the queued payload is not valid JSON.
var ErrPayload = errors.New("Write cannot be queued because its payload is not valid JSON.")

// compact returns the compact JSON form of payload (or "{}"), returning ErrPayload if invalid.
func compact(payload json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return json.RawMessage("{}"), nil
	}
	var out bytes.Buffer
	if err := json.Compact(&out, payload); err != nil {
		return nil, ErrPayload
	}
	return out.Bytes(), nil
}

// Stage writes r to the queue, populating ID, CreatedAt, trimmed Summary, default Origin, and compact Payload.
func (q Queue) Stage(ctx context.Context, r Record) (Record, error) {
	payload, err := compact(r.Payload)
	if err != nil {
		return Record{}, err
	}
	r.ID, r.CreatedAt, r.RevisedAt, r.Payload = strs.Random(4), epoch(time.Now()), 0, payload
	r.Summary = strings.TrimSpace(r.Summary)
	r.Origin = cmp.Or(r.Origin, Foreground)
	err = q.locked(ctx, func() error { return q.write(r) })
	return r, err
}

func (q Queue) write(r Record) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(q.path(r.ID), data, 0o600)
}

// List returns pending writes oldest first and the count of unreadable files, or empty results if the directory does not exist.
func (q Queue) List() ([]Record, int, error) {
	entries, err := os.ReadDir(q.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var out []Record
	unreadable := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".json") {
			continue
		}
		r, err := read(filepath.Join(q.Dir, name))
		if err != nil {
			unreadable++
			continue
		}
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b Record) int { return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID)) })
	return out, unreadable, nil
}

func read(path string) (Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(bytes.TrimPrefix(data, byteOrderMark), &r); err != nil {
		return Record{}, err
	}
	if r.Payload, err = compact(r.Payload); err != nil {
		return Record{}, err
	}
	if r.ID == "" {
		r.ID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return r, nil
}

// Get returns the pending write for id, or ErrGone if absent.
func (q Queue) Get(id string) (Record, error) {
	if !valid(id) {
		return Record{}, ErrGone
	}
	r, err := read(q.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, ErrGone
	}
	return r, err
}

// Discard removes the pending write for id, or returns ErrGone if absent.
func (q Queue) Discard(ctx context.Context, id string) error {
	if !valid(id) {
		return ErrGone
	}
	return q.locked(ctx, func() error {
		err := os.Remove(q.path(id))
		if errors.Is(err, fs.ErrNotExist) {
			return ErrGone
		}
		return err
	})
}

// Revise updates Action, Summary, Target, Payload, and RevisedAt for id while preserving origin metadata.
func (q Queue) Revise(ctx context.Context, id string, change Record) (Record, error) {
	payload, err := compact(change.Payload)
	if err != nil {
		return Record{}, err
	}
	var out Record
	err = q.locked(ctx, func() error {
		r, err := q.Get(id)
		if err != nil {
			return err
		}
		r.Action, r.Target, r.Payload, r.RevisedAt = change.Action, change.Target, payload, epoch(time.Now())
		if summary := strings.TrimSpace(change.Summary); summary != "" {
			r.Summary = summary
		}
		out = r
		return q.write(r)
	})
	return out, err
}

// Take applies id under the queue lock and removes it on success, leaving it queued if apply returns an error.
func (q Queue) Take(ctx context.Context, id string, apply func(r Record) error) error {
	return q.locked(ctx, func() error {
		r, err := q.Get(id)
		if err != nil {
			return err
		}
		if err := apply(r); err != nil {
			return err
		}
		return os.Remove(q.path(id))
	})
}

// Expire removes writes older than age and returns them oldest first, or returns nil if age <= 0.
func (q Queue) Expire(ctx context.Context, age time.Duration, now time.Time) ([]Record, error) {
	if age <= 0 {
		return nil, nil
	}
	var gone []Record
	err := q.locked(ctx, func() error {
		records, _, err := q.List()
		if err != nil {
			return err
		}
		for _, r := range records {
			if now.Sub(r.Created()) <= age {
				continue
			}
			if err := os.Remove(q.path(r.ID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			gone = append(gone, r)
		}
		return nil
	})
	return gone, err
}

// Look records when the user last viewed the queue.
func (q Queue) Look(at time.Time) error {
	return fsx.Replace(filepath.Join(q.Dir, ".seen"), []byte(at.UTC().Format(time.RFC3339Nano)), 0o600)
}

// Seen returns when the user last viewed the queue, or zero if never.
func (q Queue) Seen() time.Time {
	data, err := os.ReadFile(filepath.Join(q.Dir, ".seen"))
	if err != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	return at
}

// targets splits r.Target on commas into individual destinations.
func targets(r Record) []string {
	return slices.DeleteFunc(strings.Split(r.Target, ","), func(name string) bool { return name == "" })
}

// Chain partitions records sharing a target with id into prerequisites up to id and dependent writes after it.
func Chain(records []Record, id string) (upTo, after []Record) {
	at := slices.IndexFunc(records, func(r Record) bool { return r.ID == id })
	if at < 0 {
		return nil, nil
	}
	names := targets(records[at])
	shares := func(r Record) bool {
		return slices.ContainsFunc(targets(r), func(name string) bool { return slices.Contains(names, name) })
	}
	for i, r := range records {
		if i != at && !shares(r) {
			continue
		}
		if i <= at {
			upTo = append(upTo, r)
		} else {
			after = append(after, r)
		}
	}
	return upTo, after
}
