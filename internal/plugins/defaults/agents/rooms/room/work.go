package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What a record of the work of a room keeps at most: past it the record says the work could not be told whole, and lists none
const (
	evidenceTasks = 128
	evidenceRuns  = 256
	evidenceBytes = 128 << 10
)

// What a record of the work of a room does not tell, which every record says
var evidenceLimits = []string{"Approvals waiting on the person are not in it.", "What a reply did outside the room is not in it.",
	"A reply missing from it may still have run."}

// Why a record of the work of a room lists nothing
const (
	// There was more work than a record holds
	PartialBounds = "too_much_work"
	// The log of the room says it changed hands in a way that does not follow, so its record names no epochs before
	PartialLineage = "lineage_unknown"
)

// A record of what the icebath that hosts a room was doing in it under one epoch, kept as it changes, so whoever takes the room over
// knows: the replies not over or whose outcome is not in the log, the runs of members of other icebaths it started, and the stop asked
// last
type Evidence struct {
	Room      string `json:"room"`
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	// Digest of the roster as it was
	Roster string `json:"roster"`
	// Seq of the newest event of the log the record follows, and the digest of that event
	Through int64  `json:"through"`
	Anchor  string `json:"anchor"`
	// Digest of the hosts of the room from its start, which History gives
	Lineage string `json:"lineage"`
	// Why the record lists nothing, empty for one that tells the work whole
	Partial string         `json:"partial,omitempty"`
	Tasks   []EvidenceTask `json:"tasks"`
	Runs    []EvidenceRun  `json:"runs"`
	Stop    EvidenceStop   `json:"stop"`
	Limits  []string       `json:"limits"`
	// How often the record changed under its epoch, from 1, and the digest of what it says
	Revision int64     `json:"revision"`
	Digest   string    `json:"digest"`
	Captured time.Time `json:"captured"`
}

// A reply a record of work names
type EvidenceTask struct {
	Task   string `json:"task"`
	Thread string `json:"thread"`
	Turn   string `json:"turn"`
	Source int64  `json:"source"`
	// Digest of the work of the reply, and who answers it: the member, and its profile or the profile and the icebath of a member elsewhere
	Digest  string `json:"digest"`
	Member  string `json:"member"`
	Answers string `json:"answers"`
	// How it stood
	Status     string `json:"status"`
	Generation int64  `json:"generation"`
	Cancels    int64  `json:"cancels"`
	Settlement string `json:"settlement,omitempty"`
	Cancel     string `json:"cancel,omitempty"`
}

// A run of a reply of a member of another icebath a record of work names
type EvidenceRun struct {
	Task         string `json:"task"`
	Generation   int64  `json:"generation"`
	Member       string `json:"member"`
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	Run          string `json:"run"`
}

// The stop of a room a record of work names last: its seq in the log and its id, none for a room never stopped
type EvidenceStop struct {
	Seq    int64  `json:"seq"`
	Cancel string `json:"cancel,omitempty"`
}

// The digest of what the record says, its revision, digest and time aside
func (e Evidence) digest() (string, error) {
	e.Revision, e.Digest, e.Captured = 0, "", time.Time{}
	return digestOf(e)
}

// Sha256 hex of the JSON of a value
func digestOf(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// One span of the hosts of a room: the icebath that hosted it, at which epoch, from which seq of its log on
type Span struct {
	Authority string `json:"authority"`
	Epoch     int64  `json:"epoch"`
	From      int64  `json:"from"`
}

// The hosts of the room from its start, from the changes of hands its log tells, each span the one before handed on. A room that never
// changed hands has one span
func history(ctx context.Context, q sqlitex.Querier, found Room) ([]Span, error) {
	transfers, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind IN (?, ?) ORDER BY seq`, found.ID,
		KindClaim, KindLoss)
	if err != nil {
		return nil, err
	}
	if len(transfers) == 0 {
		return []Span{{Authority: found.Authority, Epoch: found.Epoch, From: 0}}, nil
	}
	var spans []Span
	for _, event := range transfers {
		previous, next, epoch := "", "", int64(0)
		switch said := event.Payload.(type) {
		case Claim:
			previous, next, epoch = said.Previous, said.Authority, said.Epoch
		case Loss:
			previous, next, epoch = said.Previous, said.Authority, said.Epoch
		}
		if len(spans) == 0 {
			spans = append(spans, Span{Authority: previous, Epoch: epoch - 1, From: 0})
		}
		last := spans[len(spans)-1]
		if last.Authority != previous || epoch != last.Epoch+1 || event.Epoch != epoch || event.Actor != handover() {
			return nil, refuse(causeInvalid, "The log of the room %s says it changed hands at event %d in a way that does not follow from "+
				"the host before.", found.ID, event.Seq)
		}
		spans = append(spans, Span{Authority: next, Epoch: epoch, From: event.Seq})
	}
	if last := spans[len(spans)-1]; last.Authority != found.Authority || last.Epoch != found.Epoch {
		return nil, refuse(causeInvalid, "The log of the room %s does not say how it came to be hosted where it is.", found.ID)
	}
	return spans, nil
}

// The hosts of the room from its start, of a disbanded room whose log is kept too
func (s *Store) History(ctx context.Context, room string) ([]Span, error) {
	var out []Span
	err := s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, true)
		if err != nil {
			return err
		}
		out, err = history(ctx, q, found)
		return err
	})
	return out, err
}

// Takes what the room is doing into its record of work under its epoch, in the write at hand, for a room this installation hosts. What
// the record can't tell is said in it rather than failing the write it rides on, which never waits on a record
func (t *tx) capture(ctx context.Context, room string) error {
	var self string
	if err := t.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'authority'`).Scan(&self); err != nil {
		return err
	}
	found, ok, err := roomOf(ctx, t, room)
	if err != nil || !ok || !found.Live() || found.Authority != self {
		return err
	}
	evidence, err := t.survey(ctx, found)
	if err != nil {
		return err
	}
	var revision int64
	var kept string
	err = t.QueryRowContext(ctx, `SELECT revision, digest FROM work WHERE room_id = ? AND authority = ? AND epoch = ?`, found.ID,
		found.Authority, found.Epoch).Scan(&revision, &kept)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case kept == evidence.Digest:
		return nil
	}
	evidence.Revision = revision + 1
	return t.keepEvidence(ctx, evidence)
}

// Keeps the record of work as the one of its room, host and epoch
func (t *tx) keepEvidence(ctx context.Context, evidence Evidence) error {
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) VALUES (?, ?, ?, ?, ?, `+
		`?, ?) ON CONFLICT (room_id, authority, epoch) DO UPDATE SET revision = excluded.revision, digest = excluded.digest, `+
		`record = excluded.record, captured_at = excluded.captured_at`, evidence.Room, evidence.Authority, evidence.Epoch, evidence.Revision,
		evidence.Digest, string(encoded), t.stamp())
	return err
}

// The work of the room as it stands now, its digest made, its revision left for the caller to give
func (t *tx) survey(ctx context.Context, found Room) (Evidence, error) {
	evidence := Evidence{Room: found.ID, Authority: found.Authority, Epoch: found.Epoch, Through: found.Latest, Limits: evidenceLimits,
		Tasks: []EvidenceTask{}, Runs: []EvidenceRun{}, Captured: time.UnixMilli(t.stamp())}
	var err error
	if evidence.Roster, err = digestOf(found.Members); err != nil {
		return Evidence{}, err
	}
	if found.Latest > 0 {
		var id, kind, actor, payload string
		var epoch, at int64
		if err := t.QueryRowContext(ctx, `SELECT id, kind, actor, epoch, payload, created_at FROM events WHERE room_id = ? AND seq = ?`,
			found.ID, found.Latest).Scan(&id, &kind, &actor, &epoch, &payload, &at); err != nil {
			return Evidence{}, err
		}
		if evidence.Anchor, err = digestOf([]any{found.Latest, id, kind, actor, epoch, payload, at}); err != nil {
			return Evidence{}, err
		}
	}
	spans, err := history(ctx, t, found)
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) {
			return Evidence{}, err
		}
		log.Warn().Str("room", found.ID).Err(err).Msg("The record of the work of a room names no hosts before")
		evidence.Partial = PartialLineage
	} else if evidence.Lineage, err = digestOf(spans); err != nil {
		return Evidence{}, err
	}
	var cancel string
	err = t.QueryRowContext(ctx, `SELECT seq, payload FROM events WHERE room_id = ? AND kind = ? ORDER BY seq DESC LIMIT 1`, found.ID,
		KindHalt).Scan(&evidence.Stop.Seq, &cancel)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return Evidence{}, err
	default:
		var halt Halt
		if err := json.Unmarshal([]byte(cancel), &halt); err != nil {
			return Evidence{}, err
		}
		evidence.Stop.Cancel = halt.Cancel
	}
	tasks, err := tasksOf(ctx, t, `SELECT `+taskColumns+` FROM tasks t WHERE room_id = ? AND (status NOT IN ('settled', 'failed', `+
		`'cancelled') OR NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id AND p.task_id = t.id AND p.kind IN `+
		`('turn.settled', 'turn.failed', 'turn.cancelled'))) `+taskOrder+` LIMIT ?`, found.ID, evidenceTasks+1)
	if err != nil {
		return Evidence{}, err
	}
	receipts, err := openReceipts(ctx, t, found.ID)
	if err != nil {
		return Evidence{}, err
	}
	if len(tasks) > evidenceTasks || len(receipts) > evidenceRuns {
		evidence.Partial = PartialBounds
	} else {
		for _, task := range tasks {
			member, _ := found.Member(task.Work.Member)
			evidence.Tasks = append(evidence.Tasks, EvidenceTask{Task: task.Task, Thread: task.Thread, Turn: task.Turn, Source: task.Work.Source,
				Digest: task.Digest, Member: task.Work.Member, Answers: member.Answers(), Status: task.Status, Generation: task.Generation,
				Cancels: task.Cancels, Settlement: task.Settlement, Cancel: task.Cancel})
		}
		for _, receipt := range receipts {
			evidence.Runs = append(evidence.Runs, EvidenceRun{Task: receipt.Task, Generation: receipt.Generation, Member: receipt.Member,
				Installation: receipt.Installation, Profile: receipt.Profile, Run: receipt.Run})
		}
	}
	if evidence.Digest, err = evidence.digest(); err != nil {
		return Evidence{}, err
	}
	if encoded, err := json.Marshal(evidence); err != nil {
		return Evidence{}, err
	} else if len(encoded) > evidenceBytes {
		evidence.Tasks, evidence.Runs, evidence.Partial = []EvidenceTask{}, []EvidenceRun{}, PartialBounds
		if evidence.Digest, err = evidence.digest(); err != nil {
			return Evidence{}, err
		}
	}
	return evidence, nil
}

// The records of the work of the room, the one of its epoch now first, then those of the hosts before as each handed them on
func (s *Store) Records(ctx context.Context, room string) ([]Evidence, error) {
	var out []Evidence
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT record FROM work WHERE room_id = ? ORDER BY epoch DESC, authority`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var record string
			if err := rows.Scan(&record); err != nil {
				return err
			}
			var evidence Evidence
			if err := json.Unmarshal([]byte(record), &evidence); err != nil {
				return err
			}
			out = append(out, evidence)
		}
		return rows.Err()
	})
	return out, err
}

// The record of the work of the room under the epoch it is hosted at now, as this installation keeps it; false when it keeps none
func (s *Store) Evidence(ctx context.Context, room string) (Evidence, bool, error) {
	var evidence Evidence
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, true)
		if err != nil {
			return err
		}
		var record string
		err = q.QueryRowContext(ctx, `SELECT record FROM work WHERE room_id = ? AND authority = ? AND epoch = ?`, found.ID, found.Authority,
			found.Epoch).Scan(&record)
		if errors.Is(err, sql.ErrNoRows) {
			evidence, ok = Evidence{}, false
			return nil
		}
		if err != nil {
			return err
		}
		ok = true
		return json.Unmarshal([]byte(record), &evidence)
	})
	return evidence, ok, err
}

// Refusal of a record of work handed on by another icebath that is not what it says: its room, its bounds and its digest
func (e Evidence) check(room string) error {
	if e.Room != room || e.Epoch < 1 || e.Revision < 1 {
		return refuse(causeInvalid, "The record of the work of the room names another room or no epoch.")
	}
	if err := exact(e.Authority, "icebath that hosts a room"); err != nil {
		return err
	}
	if len(e.Tasks) > evidenceTasks || len(e.Runs) > evidenceRuns {
		return refuse(causeInvalid, "The record of the work of the room lists more than a record holds.")
	}
	digest, err := e.digest()
	if err != nil {
		return err
	}
	if digest != e.Digest {
		return refuse(causeInvalid, "The record of the work of the room does not match its digest.")
	}
	return nil
}
