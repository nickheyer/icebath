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

// These constants size the log index that the policy reads. The policy picks the next room reply from the events in the one discussion
// that has not come to rest. The index keeps those events apart while the log grows, so no decision reads a full log, however long the
// log gets. The index never removes an event from the log itself
const (
	// minActive is the minimum discussion capacity, in events, that the index keeps for the policy, regardless of the settings
	minActive = 64
	// maxDeferrals is the maximum number of deferred replies in one discussion that the policy reads
	maxDeferrals = 64
	// transcriptKept is the number of recent thread messages in the transcript, so the members can read the messages that came before
	// the current discussion
	transcriptKept = 24
)

// reopened lists the event kinds that a continued discussion puts back into the events that the policy reads. The pick of who takes its
// message comes back too, as the policy plans the first round of the discussion from it again
const reopened = "'message.member', 'turn.settled', 'turn.failed', 'turn.cancelled', 'turn.deferred', 'room.continued', 'room.routed', " +
	"'room.assignment'"

// Snapshot is the room state that the policy reads at one point in the room log
type Snapshot struct {
	// Through is the seq for the last indexed event, and Stopped is the seq for the last stop request. Stopped is 0 when the room work
	// never stopped
	Through int64
	Stopped int64
	// Thread is the thread for the oldest open discussion: a discussion that did not come to rest and was not stopped. Thread is empty
	// when the room has no open discussion
	Thread string
	// Events lists the discussion events together with the last thread messages before the discussion and the events that ended their
	// replies, oldest first
	Events []Event
	// Watermarks maps each member id to the seq for the last event that the member read on that thread
	Watermarks map[string]int64
}

// Widen raises the index capacity for one discussion to at least events, the count that the current discussion settings allow. It
// returns the capacity, which never shrinks, so a discussion that started under wider settings is still read in full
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

// capacityOf returns the index capacity: the maximum number of events in one discussion that the index gives the policy
func capacityOf(ctx context.Context, q sqlitex.Querier) (int64, error) {
	var kept int64
	err := q.QueryRowContext(ctx, `SELECT events FROM capacity WHERE one = 1`).Scan(&kept)
	if errors.Is(err, sql.ErrNoRows) {
		return minActive, nil
	}
	return max(kept, minActive), err
}

// sync brings the room index up to the newest event in the room log. It reads each event once and in order, one log page at a time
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
				return errors.New("The room's log could not be read from its index position, so the room was not changed.")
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

// index adds one log event to the index by its kind. The index skips every kind that the policy does not use for its decisions
func (t *tx) index(ctx context.Context, event Event) error {
	switch said := event.Payload.(type) {
	case Message:
		// The message starts the thread discussion and replaces any earlier discussion on the thread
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
		// The reply joins the discussion events here. It joins the thread transcript later, when the settlement for its turn points at
		// the reply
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
		// The policy stops reading a discussion that came to rest, and its thread waits for the next message
		if _, err := t.ExecContext(ctx, `DELETE FROM active WHERE room_id = ? AND discussion = ?`, event.Room, said.Discussion); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `DELETE FROM threads WHERE room_id = ? AND thread = ?`, event.Room, said.Thread)
		return err
	case Continuation:
		return t.reopen(ctx, event, said)
	case Routed:
		// The pick of who takes the message joins the discussion events, as the policy plans its first round from it
		_, err := t.joined(ctx, event, Coordinates{Discussion: said.Discussion, Thread: said.Thread})
		return err
	case Assignment:
		_, err := t.joined(ctx, event, Coordinates{Discussion: said.Discussion, Thread: said.Thread})
		return err
	case Halt:
		_, err := t.ExecContext(ctx, `UPDATE cursors SET stopped_seq = MAX(stopped_seq, ?) WHERE room_id = ?`, event.Seq, event.Room)
		return err
	}
	return nil
}

// activate adds the event to the discussion events that the policy reads
func (t *tx) activate(ctx context.Context, event Event, thread, discussion string) error {
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO active (room_id, seq, thread, discussion, kind) VALUES (?, ?, ?, ?, ?)`, event.Room,
		event.Seq, thread, discussion, event.Kind())
	return err
}

// joined adds a reply event to the discussion events that the policy reads, when the policy still reads that discussion. It reports
// whether the policy still reads the discussion
func (t *tx) joined(ctx context.Context, event Event, at Coordinates) (bool, error) {
	var known bool
	if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM active WHERE room_id = ? AND discussion = ?)`, event.Room,
		at.Discussion).Scan(&known); err != nil || !known {
		return false, err
	}
	return true, t.activate(ctx, event, at.Thread, at.Discussion)
}

// ended records how a reply ended. It adds the end event to the discussion events that the policy reads, and records that the log has
// the task outcome, with the try number for a deferred reply
func (t *tx) ended(ctx context.Context, event Event, at Coordinates, generation int64) error {
	if _, err := t.joined(ctx, event, at); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO publications (room_id, task_id, kind, generation, seq) VALUES (?, ?, ?, ?, ?)`,
		event.Room, at.Task, event.Kind(), generation, event.Seq)
	return err
}

// closed records a reply that ended without a posted message: how it ended, the end event in the thread transcript, and the last event
// that its member read
func (t *tx) closed(ctx context.Context, event Event, at Coordinates, generation, seen int64) error {
	if err := t.ended(ctx, event, at, generation); err != nil {
		return err
	}
	if err := t.transcribe(ctx, event.Room, at.Thread, event.Seq, event.Kind(), 0); err != nil {
		return err
	}
	return t.mark(ctx, event.Room, at.Thread, at.Member, seen)
}

// mark records the last event that the member read on the thread. A mark never moves back to an older event
func (t *tx) mark(ctx context.Context, room, thread, member string, seen int64) error {
	if seen <= 0 {
		return nil
	}
	_, err := t.ExecContext(ctx, `INSERT INTO watermarks (room_id, thread, member_id, seen_seq) VALUES (?, ?, ?, ?) ON CONFLICT (room_id, `+
		`thread, member_id) DO UPDATE SET seen_seq = MAX(seen_seq, excluded.seen_seq)`, room, thread, member, seen)
	return err
}

// transcribe adds the event to the thread transcript, with the settling event for a reply. After a message or a reply, it drops every
// transcript entry older than the transcriptKept newest messages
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

// reopen puts a discussion that the user continued back into the events that the policy reads. The thread points at the discussion
// again, and the discussion replies and their end events return too. It changes nothing when the log has no user message with the
// discussion id, or when a newer user message on the thread came between the discussion start and the continuation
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

// discussionEvents returns the events that the policy reads for the discussion, oldest first: the discussion events and the earlier
// thread transcript. It refuses a discussion with more events than the index capacity instead of reading only part of the discussion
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
	// The thread transcript has a bound: it keeps transcriptKept messages, and only a bounded number of end events fits between two
	// messages
	kept := int64(math.MaxInt64)
	if capacity <= math.MaxInt64/transcriptKept-maxDeferrals-2 {
		kept = transcriptKept * (capacity + maxDeferrals + 2)
	}
	if read > capacity || deferrals > maxDeferrals || said > kept {
		return nil, errors.New("The discussion is over the room's read limit, so the room was not changed. Stop the room's " +
			"work, then send a new message.")
	}
	return events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND seq IN (SELECT seq FROM active WHERE room_id = ? AND `+
		`discussion = ? UNION SELECT seq FROM transcript WHERE room_id = ? AND thread = ? UNION SELECT settled_seq FROM transcript WHERE `+
		`room_id = ? AND thread = ? AND settled_seq IS NOT NULL) ORDER BY seq`, room, room, discussion, room, thread, room, thread)
}

// Snapshot brings the room index up to date and returns the state that the policy reads: the oldest open discussion, which did not come
// to rest and was not stopped, and the last event that each member read on its thread. It refuses ErrNoRoom for a room that is gone or
// disbanded
func (s *Store) Snapshot(ctx context.Context, room string) (Snapshot, error) {
	room, err := ident(room, "room id")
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

// Pause is the continue state for a discussion that came to rest
type Pause struct {
	// Discussion is the discussion id, and Thread is the discussion thread. Both are empty when no discussion in the room came to rest
	Discussion string
	Thread     string
	// Grants counts the times that the user continued the discussion
	Grants int
	// Paused reports whether the discussion rests at its round or reply limit and no event after its first message stopped or replaced
	// it: no stop request, no roster edit and no newer user message on its thread
	Paused bool
	// Latest is the log seq at the time of this read. The event that continues the discussion is fenced on this seq
	Latest int64
}

// Pause reads the continue state for the discussion, or for the discussion that came to rest last when the discussion id is empty. It
// refuses ErrInvalid for an id that is not a discussion in the room, and ErrNoRoom for a room that is gone or disbanded
func (s *Store) Pause(ctx context.Context, room, discussion string) (Pause, error) {
	room, err := ident(room, "room id")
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
			return refuse(causeInvalid, "%s is not a discussion in the room. A discussion's id is the id from its first message.",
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
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE room_id = ? AND seq > ? `+
			`AND (kind IN ('room.stop_requested', 'room.members_changed') OR (kind = 'message.user' AND thread = ?)))`,
			room, source.Seq, message.Thread).Scan(&replaced); err != nil {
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

// Published reports whether the index recorded the log outcome for the current task state. For a deferred task, the outcome is the
// deferral at the current try. For a task that ended, it is the event that ended the task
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

// Unpublished returns the room tasks that ended or were deferred but have no recorded log outcome in the index, in task order. Those
// outcomes remain to be written
func (s *Store) Unpublished(ctx context.Context, room string) ([]Task, error) {
	room, err := ident(room, "room id")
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

// TaskEvents returns, oldest first, the source events for the task and the events written for the task so far. Replaying the reply and
// choosing the outcome to write both read these events: the message that the task answers, the messages that its member received, the
// newest user message on its thread, and the reply and the task outcome already in the log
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
			return errors.New("A source message for the reply is no longer in the log, so the reply was left alone.")
		}
		var thread string
		for _, event := range handed {
			if message, ok := event.Payload.(Message); ok && event.Seq == task.Work.Source {
				thread = message.Thread
			}
		}
		if thread == "" {
			return errors.New("The reply answers an event that is not a user message, so the reply was not changed.")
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
