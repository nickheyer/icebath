// Writes held for a person's approval because nobody could give it when they were asked for, such as those of a review nobody watches, a
// scheduled job or a subagent: each one a JSON file of its subsystem's folder in alpha's shape, kept until a person approves it, changes
// it or refuses it, or until it is older than the queue keeps writes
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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Subsystems whose writes wait, each a folder of its own under the profile's pending folder
const (
	Skills = "skills"
	Memory = "memory"
)

// Who asked for a write: the agent in a session, or a review or the curator nobody asked for
const (
	Foreground = "foreground"
	Review     = "background_review"
	Curator    = "curator"
)

// Longest a change of the queue waits for another process that holds it
const lockWait = 10 * time.Second

// Bytes a file written by some editors opens with, which the JSON of a record never holds
var byteOrderMark = []byte{0xef, 0xbb, 0xbf}

// A write held for approval, as alpha keeps it, and what alpha left out: the session that asked, the place it was asked in, why it waits
// and what it writes to
type Record struct {
	ID        string `json:"id"`
	Subsystem string `json:"subsystem"`
	// What the write does, such as create, patch or batch for a skill
	Action string `json:"action"`
	// One line of what it would change
	Summary string `json:"summary"`
	Origin  string `json:"origin"`
	// Seconds since the epoch it was held at
	CreatedAt float64 `json:"created_at"`
	// The write itself, as the subsystem applies it
	Payload json.RawMessage `json:"payload"`
	// Session that asked, the place it was asked in, such as cron or telegram, and why nobody could approve it there
	Session string `json:"session,omitempty"`
	Source  string `json:"source,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// What it writes to, such as the skill or the file of notes, by which writes to one thing are applied in order
	Target string `json:"target,omitempty"`
	// Seconds since the epoch a person last changed it, zero for never
	RevisedAt float64 `json:"revised_at,omitempty"`
}

// When the record was held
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

// The writes of one subsystem held for approval: the files of its folder, every change of them under the folder's lock, which other
// processes wait for
type Queue struct {
	Dir string
}

// Queue of the subsystem under the profile's folder
func Of(profileDir, subsystem string) Queue {
	return Queue{Dir: filepath.Join(profileDir, "pending", subsystem)}
}

// Error of a write that is no longer waiting
var ErrGone = errors.New("That write is no longer waiting.")

func (q Queue) path(id string) string {
	return filepath.Join(q.Dir, id+".json")
}

// Holds the queue's lock while the change runs
func (q Queue) locked(ctx context.Context, change func() error) error {
	release, err := fsx.Lock(ctx, filepath.Join(q.Dir, ".lock"), lockWait)
	if err != nil {
		return err
	}
	defer release()
	return change()
}

// Whether the id is one the queue gives, so no id reaches outside its folder
func valid(id string) bool {
	return id != "" && strings.Trim(id, "0123456789abcdef") == ""
}

// Error of a write whose payload is no JSON
var ErrPayload = errors.New("The write can't be held, as what it writes is not JSON.")

// The payload in its compact form, which every record holds and hands back, an empty one as an empty object; ErrPayload for one that is
// no JSON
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

// Holds the write, answering it as it is kept: its id, the time it was held, its summary trimmed, the agent as who asked when it names
// nobody, its payload compact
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

// The writes waiting, oldest first, and how many files of the folder could not be read as one; none for a folder that is not there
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

// The write of the id, ErrGone when it is not waiting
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

// Drops the write of the id, ErrGone when it is not waiting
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

// Puts what a person changed the write to in place of what it held: what it does, its summary, what it writes to and the write itself, so
// approving it applies exactly what they saw; who asked, where, when and why stay, and the time they changed it is kept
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

// Applies the write of the id with the queue held, so no other process applies it at once, and takes it out once it went; it stays
// waiting when apply fails, the error said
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

// Drops the writes held longer than the age, answering them, oldest first; nothing for no age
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

// Notes that a person looked at the queue now
func (q Queue) Look(at time.Time) error {
	return fsx.Replace(filepath.Join(q.Dir, ".seen"), []byte(at.UTC().Format(time.RFC3339Nano)), 0o600)
}

// When a person last looked at the queue, zero for never
func (q Queue) Seen() time.Time {
	data, err := os.ReadFile(filepath.Join(q.Dir, ".seen"))
	if err != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	return at
}

// Things a write writes to, its target split at commas, as a write of several skills names them all
func targets(r Record) []string {
	return slices.DeleteFunc(strings.Split(r.Target, ","), func(name string) bool { return name == "" })
}

// The writes sharing a thing written to with the write of the id, held up to it, oldest first, and those held after it: what approving it
// applies first, and what refusing it for a conflict refuses with it. A write that names nothing it writes to stands alone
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
