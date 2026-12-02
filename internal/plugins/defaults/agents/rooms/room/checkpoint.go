package room

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// What the index of a log keeps for the policy. The policy decides the next reply of a room from the events of the one discussion that
// is not at rest, and the index holds those apart as the log grows, so no decision reads a whole log however long it gets. Nothing of
// the log itself is ever removed for it
const (
	// Fewest events of one discussion the policy is always handed, whatever the settings ask
	minActive = 64
	// Most replies put off of one discussion the policy is handed
	maxDeferrals = 64
	// Messages of a thread kept for what its members are told of what was said before the discussion at hand
	transcriptKept = 24
)

// Kinds a discussion that goes on again takes back into what the policy reads of it
const reopened = "'message.member', 'turn.settled', 'turn.failed', 'turn.cancelled', 'turn.deferred', 'room.continued'"

// What the policy reads of a room at one point of its log
type Snapshot struct {
	// Seq of the newest event the index has read, and of the newest stop of the room's work, 0 for none
	Through int64
	Stopped int64
	// Thread of the oldest discussion that is not at rest and was not stopped, empty when every one is
	Thread string
	// Events of that discussion, with the last messages of its thread before it and how their replies ended, oldest first
	Events []Event
	// Seq of the newest event each member read on that thread, by the id of the member
	Watermarks map[string]int64
}

// Has the index hold at least as many events of one discussion as given from now on, such as the settings of the discussions allow;
// what it holds, which never gets less, so a discussion started under wider settings is still read whole
func (s *Store) Widen(ctx context.Context, events int64) (int64, error) {
	var kept int64
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT INTO capacity (one, events) VALUES (1, ?) ON CONFLICT (one) DO UPDATE SET events = `+
			`MAX(events, excluded.events)`, max(events, minActive)); err != nil {
			return err
		}
		return t.QueryRowContext(ctx, `SELECT events FROM capacity WHERE one = 1`).Scan(&kept)
	})
	return kept, err
}

// Most events of one discussion the index hands the policy
func capacityOf(ctx context.Context, q sqlitex.Querier) (int64, error) {
	var kept int64
	err := q.QueryRowContext(ctx, `SELECT events FROM capacity WHERE one = 1`).Scan(&kept)
	if errors.Is(err, sql.ErrNoRows) {
		return minActive, nil
	}
	return max(kept, minActive), err
}

// Brings the index of the room up to the newest event of its log, each event read once and in order, a read of events at a time
func (s *Store) sync(ctx context.Context, room string) error {
	for {
		done := false
		err := s.write(ctx, func(t *tx) error {
			done = false
			found, err := wanted(ctx, t, room, false)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO cursors (room_id) VALUES (?)`, room); err != nil {
				return err
			}
			var cursor int64
			if err := t.QueryRowContext(ctx, `SELECT through_seq FROM cursors WHERE room_id = ?`, room).Scan(&cursor); err != nil {
				return err
			}
			switch {
			case cursor > found.Latest:
				return errors.New("The index of the room is ahead of its log, so the room was left alone. Disband it and start a new one.")
			case cursor == found.Latest:
				done = true
				return nil
			}
			batch, err := events(ctx, t, pageQuery, room, cursor, PageLimit, pageBytes)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return errors.New("The log of the room could not be read on from where its index stands, so the room was left alone.")
			}
			for _, event := range batch {
				if err := t.index(ctx, event); err != nil {
					return err
				}
			}
			last := batch[len(batch)-1]
			if _, err := t.ExecContext(ctx, `UPDATE cursors SET through_seq = ?, updated_at = ? WHERE room_id = ?`, last.Seq,
				last.At.UnixMilli(), room); err != nil {
				return err
			}
			done = last.Seq >= found.Latest
			return nil
		})
		if err != nil || done {
			return err
		}
	}
}

// Takes one event of the log into the index, by its kind; every kind the policy does not decide by is passed over
func (t *tx) index(ctx context.Context, event Event) error {
	switch said := event.Payload.(type) {
	case Message:
		// The thread goes on with this message as its discussion, whatever it was at before
		if _, err := t.ExecContext(ctx, `INSERT INTO threads (room_id, thread, discussion, user_seq) VALUES (?, ?, ?, ?) ON CONFLICT `+
			`(room_id, thread) DO UPDATE SET discussion = excluded.discussion, user_seq = excluded.user_seq`, event.Room, said.Thread,
			event.ID, event.Seq); err != nil {
			return err
		}
		if err := t.activate(ctx, event, said.Thread, event.ID); err != nil {
			return err
		}
		return t.transcribe(ctx, event.Room, said.Thread, event.Seq, KindMessage, 0)
	case Reply:
		// A reply joins what is said in its thread only once its turn settled with it
		_, err := t.joined(ctx, event, said.Coordinates)
		return err
	case Settlement:
		if err := t.ended(ctx, event, said.Coordinates, 0); err != nil {
			return err
		}
		seen := said.Seen
		if said.Reply == "" {
			if err := t.transcribe(ctx, event.Room, said.Thread, event.Seq, KindSettlement, 0); err != nil {
				return err
			}
		} else if reply, ok, err := eventOf(ctx, t, event.Room, said.Reply); err != nil {
			return err
		} else if posted, isReply := reply.Payload.(Reply); ok && isReply && posted.Discussion == said.Discussion {
			seen = max(seen, reply.Seq)
			if err := t.transcribe(ctx, event.Room, said.Thread, reply.Seq, KindReply, event.Seq); err != nil {
				return err
			}
		}
		return t.mark(ctx, event.Room, said.Thread, said.Member, seen)
	case Failure:
		return t.closed(ctx, event, said.Coordinates, 0, said.Seen)
	case Cancellation:
		return t.closed(ctx, event, said.Coordinates, 0, said.Seen)
	case Deferral:
		return t.closed(ctx, event, said.Coordinates, said.Generation, said.Seen)
	case Activity:
		// A discussion at rest is no longer read, and its thread waits for the next message
		if _, err := t.ExecContext(ctx, `DELETE FROM active WHERE room_id = ? AND discussion = ?`, event.Room, said.Discussion); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `DELETE FROM threads WHERE room_id = ? AND thread = ?`, event.Room, said.Thread)
		return err
	case Continuation:
		return t.reopen(ctx, event, said)
	case Halt:
		_, err := t.ExecContext(ctx, `UPDATE cursors SET stopped_seq = MAX(stopped_seq, ?) WHERE room_id = ?`, event.Seq, event.Room)
		return err
	}
	return nil
}

// Puts the event among those the policy reads of the discussion
func (t *tx) activate(ctx context.Context, event Event, thread, discussion string) error {
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO active (room_id, seq, thread, discussion, kind) VALUES (?, ?, ?, ?, ?)`, event.Room,
		event.Seq, thread, discussion, event.Kind())
	return err
}

// Puts an event of a reply among those the policy reads of its discussion, when that discussion is still read; whether it is
func (t *tx) joined(ctx context.Context, event Event, at Coordinates) (bool, error) {
	var known bool
	if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM active WHERE room_id = ? AND discussion = ?)`, event.Room,
		at.Discussion).Scan(&known); err != nil || !known {
		return false, err
	}
	return true, t.activate(ctx, event, at.Thread, at.Discussion)
}

// Notes how a reply ended: among what the policy reads of its discussion, and as the outcome of its task that is in the log, of the try
// given for a reply put off
func (t *tx) ended(ctx context.Context, event Event, at Coordinates, generation int64) error {
	if _, err := t.joined(ctx, event, at); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO publications (room_id, task_id, kind, generation, seq) VALUES (?, ?, ?, ?, ?)`,
		event.Room, at.Task, event.Kind(), generation, event.Seq)
	return err
}

// Notes a reply that ended with nothing posted: how it ended, in its thread, and what its member had read
func (t *tx) closed(ctx context.Context, event Event, at Coordinates, generation, seen int64) error {
	if err := t.ended(ctx, event, at, generation); err != nil {
		return err
	}
	if err := t.transcribe(ctx, event.Room, at.Thread, event.Seq, event.Kind(), 0); err != nil {
		return err
	}
	return t.mark(ctx, event.Room, at.Thread, at.Member, seen)
}

// Notes the newest event the member read on the thread, never an older one than noted before
func (t *tx) mark(ctx context.Context, room, thread, member string, seen int64) error {
	if seen <= 0 {
		return nil
	}
	_, err := t.ExecContext(ctx, `INSERT INTO watermarks (room_id, thread, member_id, seen_seq) VALUES (?, ?, ?, ?) ON CONFLICT (room_id, `+
		`thread, member_id) DO UPDATE SET seen_seq = MAX(seen_seq, excluded.seen_seq)`, room, thread, member, seen)
	return err
}

// Keeps the event as part of what was said in the thread, with the event that settled it for a reply, and lets go of what was said
// before the last messages the thread keeps
func (t *tx) transcribe(ctx context.Context, room, thread string, seq int64, kind string, settled int64) error {
	var by any
	if settled > 0 {
		by = settled
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO transcript (room_id, thread, seq, kind, settled_seq) VALUES (?, ?, ?, ?, ?) ON CONFLICT `+
		`(room_id, thread, seq) DO UPDATE SET settled_seq = COALESCE(excluded.settled_seq, transcript.settled_seq)`, room, thread, seq, kind,
		by); err != nil {
		return err
	}
	if kind != KindMessage && kind != KindReply {
		return nil
	}
	var oldest int64
	err := t.QueryRowContext(ctx, `SELECT seq FROM transcript WHERE room_id = ? AND thread = ? AND kind IN ('message.user', `+
		`'message.member') ORDER BY seq DESC LIMIT 1 OFFSET ?`, room, thread, transcriptKept-1).Scan(&oldest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `DELETE FROM transcript WHERE room_id = ? AND thread = ? AND seq < ?`, room, thread, oldest)
	return err
}

// Has the policy read a discussion again that the person lets go on: its thread is at it again and its replies and how they ended are
// read again, unless a newer message of the person took the thread since
func (t *tx) reopen(ctx context.Context, event Event, said Continuation) error {
	source, ok, err := eventOf(ctx, t, event.Room, said.Discussion)
	if err != nil {
		return err
	}
	message, asked := source.Payload.(Message)
	if !ok || !asked {
		return nil
	}
	var newer bool
	if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE room_id = ? AND seq > ? AND seq <= ? AND kind = `+
		`'message.user' AND thread = ?)`, event.Room, source.Seq, event.Seq, message.Thread).Scan(&newer); err != nil || newer {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO threads (room_id, thread, discussion, user_seq) VALUES (?, ?, ?, ?) ON CONFLICT (room_id, `+
		`thread) DO UPDATE SET discussion = excluded.discussion, user_seq = excluded.user_seq`, event.Room, message.Thread, source.ID,
		source.Seq); err != nil {
		return err
	}
	if err := t.activate(ctx, source, message.Thread, source.ID); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `INSERT OR IGNORE INTO active (room_id, seq, thread, discussion, kind) SELECT room_id, seq, ?, discussion, `+
		`kind FROM events WHERE room_id = ? AND seq > ? AND seq <= ? AND discussion = ? AND kind IN (`+reopened+`)`, message.Thread, event.Room,
		source.Seq, event.Seq, source.ID)
	return err
}

// Events the policy reads of the discussion: those of the discussion itself and what its thread keeps of what was said before, oldest
// first. A discussion that holds more than the index hands over is refused rather than read in part
func discussionEvents(ctx context.Context, q sqlitex.Querier, room, thread, discussion string) ([]Event, error) {
	capacity, err := capacityOf(ctx, q)
	if err != nil {
		return nil, err
	}
	var read, deferrals, said int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(kind != 'turn.deferred'), 0), COALESCE(SUM(kind = 'turn.deferred'), 0) FROM `+
		`active WHERE room_id = ? AND discussion = ?`, room, discussion).Scan(&read, &deferrals); err != nil {
		return nil, err
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) + COUNT(settled_seq) FROM transcript WHERE room_id = ? AND thread = ?`, room,
		thread).Scan(&said); err != nil {
		return nil, err
	}
	// What a thread keeps of what was said is bounded by the messages it keeps and what may end between two of them
	kept := int64(math.MaxInt64)
	if capacity <= math.MaxInt64/transcriptKept-maxDeferrals-2 {
		kept = transcriptKept * (capacity + maxDeferrals + 2)
	}
	if read > capacity || deferrals > maxDeferrals || said > kept {
		return nil, errors.New("The discussion holds more than a room reads of one at once, so the room was left alone. Stop the work of " +
			"the room, then send a new message.")
	}
	return events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND seq IN (SELECT seq FROM active WHERE room_id = ? AND `+
		`discussion = ? UNION SELECT seq FROM transcript WHERE room_id = ? AND thread = ? UNION SELECT settled_seq FROM transcript WHERE `+
		`room_id = ? AND thread = ? AND settled_seq IS NOT NULL) ORDER BY seq`, room, room, discussion, room, thread, room, thread)
}

// What the policy reads of the room now: the index brought up to the newest event of the log, then the oldest discussion that is not
// at rest and was not stopped, with what each member read of its thread. ErrNoRoom for a room that is gone or disbanded
func (s *Store) Snapshot(ctx context.Context, room string) (Snapshot, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return Snapshot{}, err
	}
	if err := s.sync(ctx, room); err != nil {
		return Snapshot{}, err
	}
	var shot Snapshot
	err = s.read(ctx, func(q sqlitex.Querier) error {
		shot = Snapshot{Watermarks: map[string]int64{}}
		err := q.QueryRowContext(ctx, `SELECT through_seq, stopped_seq FROM cursors WHERE room_id = ?`, room).Scan(&shot.Through, &shot.Stopped)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoRoom
		}
		if err != nil {
			return err
		}
		var discussion string
		err = q.QueryRowContext(ctx, `SELECT thread, discussion FROM threads WHERE room_id = ? AND user_seq > ? ORDER BY user_seq, thread `+
			`LIMIT 1`, room, shot.Stopped).Scan(&shot.Thread, &discussion)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if shot.Events, err = discussionEvents(ctx, q, room, shot.Thread, discussion); err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT member_id, seen_seq FROM watermarks WHERE room_id = ? AND thread = ?`, room, shot.Thread)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var member string
			var seen int64
			if err := rows.Scan(&member, &seen); err != nil {
				return err
			}
			shot.Watermarks[member] = seen
		}
		return rows.Err()
	})
	if err != nil {
		return Snapshot{}, err
	}
	return shot, nil
}

// How a discussion that came to rest stands for letting it go on
type Pause struct {
	// Id of the discussion, empty when no discussion of the room came to rest yet, and the thread it is on
	Discussion string
	Thread     string
	// Times it was let go on already
	Grants int
	// It rests at the most rounds or replies it may take, and nothing stopped or replaced it since: no stop of the work of the room and
	// no newer message of the person on its thread
	Paused bool
	// Seq of the newest event of the log as this was read, which the event that lets the discussion go on is fenced on
	Latest int64
}

// How the discussion stands for letting it go on, the one that came to rest last when none is named. ErrInvalid for an id that is no
// discussion of the room, ErrNoRoom for a room that is gone or disbanded
func (s *Store) Pause(ctx context.Context, room, discussion string) (Pause, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return Pause{}, err
	}
	var pause Pause
	err = s.read(ctx, func(q sqlitex.Querier) error {
		pause = Pause{}
		found, err := wanted(ctx, q, room, false)
		if err != nil {
			return err
		}
		pause.Latest = found.Latest
		if discussion == "" {
			rested, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind = 'room.activity' ORDER BY seq DESC `+
				`LIMIT 1`, room)
			if err != nil || len(rested) == 0 {
				return err
			}
			_, discussion, _ = rested[0].Payload.of()
		}
		source, ok, err := eventOf(ctx, q, room, discussion)
		if err != nil {
			return err
		}
		message, asked := source.Payload.(Message)
		if !ok || !asked {
			return refuse(causeInvalid, "%s is no discussion of the room. A discussion is named by the id of the message that started it.",
				discussion)
		}
		pause.Discussion, pause.Thread = source.ID, message.Thread
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE room_id = ? AND discussion = ? AND kind = 'room.continued'`, room,
			source.ID).Scan(&pause.Grants); err != nil {
			return err
		}
		last, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND discussion = ? AND kind IN ('room.activity', `+
			`'room.continued') ORDER BY seq DESC LIMIT 1`, room, source.ID)
		if err != nil || len(last) == 0 {
			return err
		}
		rest, bounded := last[0].Payload.(Activity)
		if !bounded || rest.Status != ActivityBounded {
			return nil
		}
		var replaced bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE room_id = ? AND seq > ? AND (kind = 'room.stop_requested' `+
			`OR (kind = 'message.user' AND thread = ?)))`, room, source.Seq, message.Thread).Scan(&replaced); err != nil {
			return err
		}
		pause.Paused = !replaced
		return nil
	})
	if err != nil {
		return Pause{}, err
	}
	return pause, nil
}

// Whether the outcome of the task as it stands is in the log, as the index last read it: for a task put off, that it was put off at
// its try; for one that ended, how it ended
func (s *Store) Published(ctx context.Context, task Task) (bool, error) {
	query, args := `SELECT EXISTS (SELECT 1 FROM publications WHERE room_id = ? AND task_id = ? AND kind IN ('turn.settled', 'turn.failed', `+
		`'turn.cancelled'))`, []any{task.Room, task.Task}
	if task.Status == Deferred {
		query, args = `SELECT EXISTS (SELECT 1 FROM publications WHERE room_id = ? AND task_id = ? AND kind = 'turn.deferred' AND generation = `+
			`?)`, []any{task.Room, task.Task, task.Generation}
	}
	var published bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, query, args...).Scan(&published)
	})
	return published, err
}

// Tasks of the room that ended or were put off and whose outcome is not in the log, as the index last read it, in the order they go:
// what is left to write of them
func (s *Store) Unpublished(ctx context.Context, room string) ([]Task, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return nil, err
	}
	var out []Task
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = tasksOf(ctx, q, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND status IN ('settled', 'failed', 'cancelled', `+
			`'deferred') AND NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = tasks.room_id AND p.task_id = tasks.id AND (`+
			`(tasks.status = 'deferred' AND p.kind = 'turn.deferred' AND p.generation = tasks.generation) OR (tasks.status != 'deferred' `+
			`AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))) `+taskOrder, room)
		return err
	})
	return out, err
}

// Events of the log the task was made from and those written of it so far, oldest first, which telling its reply again as it was, and
// deciding what is written of how it ended, read: the message it answers, the messages its member was handed, the newest message of the
// person on its thread, and the reply and the outcome of the task already in the log
func (s *Store) TaskEvents(ctx context.Context, task Task) ([]Event, error) {
	var out []Event
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		seqs := append([]int64{task.Work.Source}, task.Work.Input.Seqs...)
		slices.Sort(seqs)
		seqs = slices.Compact(seqs)
		args := []any{task.Room}
		for _, seq := range seqs {
			args = append(args, seq)
		}
		handed, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND seq IN (`+marks(len(seqs))+`) ORDER BY seq`,
			args...)
		if err != nil {
			return err
		}
		if len(handed) != len(seqs) {
			return errors.New("A message the reply was made from is no longer in the log, so the reply was left alone.")
		}
		var thread string
		for _, event := range handed {
			if message, ok := event.Payload.(Message); ok && event.Seq == task.Work.Source {
				thread = message.Thread
			}
		}
		if thread == "" {
			return errors.New("The reply answers an event that is no message of the person, so the reply was left alone.")
		}
		newest, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind = 'message.user' AND thread = ? ORDER `+
			`BY seq DESC LIMIT 1`, task.Room, thread)
		if err != nil {
			return err
		}
		written, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND task = ? AND kind IN ('message.member', `+
			`'turn.settled', 'turn.failed', 'turn.cancelled') ORDER BY seq`, task.Room, task.Task)
		if err != nil {
			return err
		}
		out = append(append(handed, newest...), written...)
		slices.SortFunc(out, func(a, b Event) int { return cmp.Compare(a.Seq, b.Seq) })
		out = slices.CompactFunc(out, func(a, b Event) bool { return a.Seq == b.Seq })
		return nil
	})
	return out, err
}
