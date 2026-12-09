package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The reaction rules. A row of message_reactions is the one reaction of its author on its message, and seq orders the reactions of a
// message the way their authors last reacted. An author who takes a reaction back leaves a cleared mark: the author's row with an empty
// emoji, written under a new seq and seen from the start. So every reaction write deletes the author's row and inserts one with a greater
// seq, or marks reactions seen, and the reaction tally of a session, the sum of twice the seq and the seen flag of its rows, goes up with
// every write and never comes back to a value it had. ConversationMark adds the tally to the transcript revision, so a reaction moves the
// fingerprint of a replay without moving transcript_revision, the revision a compaction holds. Every read of the reactions leaves the
// cleared marks out

// reactionTally is the SQL expression of the reaction tally of the sessions whose ids the parameter ?1 holds as a JSON list
const reactionTally = `(SELECT COALESCE(SUM(2 * seq + seen), 0) FROM message_reactions WHERE session_id IN (SELECT value FROM json_each(?1)))`

func (s *store) React(ctx context.Context, id string, message int64, emoji, author string) ([]*sessionsv1.Reaction, bool, error) {
	if id == "" || message <= 0 {
		return nil, false, nil
	}
	lineage, err := s.ResumeLineage(ctx, id)
	if err != nil || len(lineage) == 0 {
		return nil, false, err
	}
	listed, err := json.Marshal(lineage)
	if err != nil {
		return nil, false, err
	}
	emoji = strings.TrimSpace(strings.ToValidUTF8(emoji, "�"))
	author = strings.ToValidUTF8(author, "�")
	var list []*sessionsv1.Reaction
	var found bool
	var touched []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		list, found, touched = nil, false, nil
		// The row is one a resume of the session shows: an active or folded row of a session of its resume lineage
		var session string
		err := tx.QueryRowContext(ctx, `SELECT session_id FROM messages WHERE id = ? AND session_id IN (SELECT value FROM json_each(?))
			AND (active = 1 OR compacted = 1)`, message, string(listed)).Scan(&session)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		// The author's emoji on the row now, empty for none and for a cleared mark
		var held string
		err = tx.QueryRowContext(ctx, `SELECT emoji FROM message_reactions WHERE message_id = ? AND author = ?`, message, author).Scan(&held)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A new emoji sets the author's reaction, or replaces the earlier one, after the reactions of the other authors. The same emoji
		// again, or an empty one, takes the reaction back, and taking back a reaction the author does not have writes nothing
		next := emoji
		if emoji == held {
			next = ""
		}
		if next != "" || held != "" {
			if err := setReaction(ctx, tx, message, session, author, next); err != nil {
				return err
			}
			touched = slices.Compact([]string{session, id})
			if err := recordChanges(ctx, tx, touched...); err != nil {
				return err
			}
		}
		list, err = reactionsOf(ctx, tx, message)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return list, true, nil
}

// setReaction writes the author's reaction on the message of the session as a new row: it deletes the row the author had there and inserts
// one with the next seq. An empty emoji writes the cleared mark, which is seen from the start
func setReaction(ctx context.Context, tx *sql.Tx, message int64, session, author, emoji string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM message_reactions WHERE message_id = ? AND author = ?`, message, author); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?, ?, ?, ?, ?, ?)`,
		message, session, author, emoji, now(), boolInt(emoji == ""))
	return err
}

// reactionsOf reads the reactions on one row in the order their authors last reacted, without the cleared marks. A row without reactions
// reads as an empty list
func reactionsOf(ctx context.Context, q querier, message int64) ([]*sessionsv1.Reaction, error) {
	rows, err := q.QueryContext(ctx, `SELECT emoji, author, at, seen FROM message_reactions WHERE message_id = ? AND emoji <> '' ORDER BY seq`,
		message)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*sessionsv1.Reaction{}
	for rows.Next() {
		var at float64
		var seen int
		r := &sessionsv1.Reaction{}
		if err := rows.Scan(&r.Emoji, &r.Author, &at, &seen); err != nil {
			return nil, err
		}
		r.At, r.Seen = trustedStamp(at), seen != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// reacted fills Reactions on each message from message_reactions, one query for the whole list, in the order the reactions came. A message
// without a stored id gets none, the cleared marks are left out, and a message's earlier Reactions are replaced. An empty list runs no query
func reacted(ctx context.Context, q querier, messages []*sessionsv1.Message) error {
	byID := map[int64][]*sessionsv1.Message{}
	var ids []int64
	for _, m := range messages {
		if m == nil || m.GetId() <= 0 {
			continue
		}
		m.Reactions = nil
		if _, known := byID[m.GetId()]; !known {
			ids = append(ids, m.GetId())
		}
		byID[m.GetId()] = append(byID[m.GetId()], m)
	}
	if len(ids) == 0 {
		return nil
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT message_id, emoji, author, at, seen FROM message_reactions WHERE message_id IN (SELECT value FROM
		json_each(?)) AND emoji <> '' ORDER BY seq`, string(listed))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var message int64
		var at float64
		var seen int
		r := &sessionsv1.Reaction{}
		if err := rows.Scan(&message, &r.Emoji, &r.Author, &at, &seen); err != nil {
			return err
		}
		r.At, r.Seen = trustedStamp(at), seen != 0
		for _, m := range byID[message] {
			m.Reactions = append(m.Reactions, r)
		}
	}
	return rows.Err()
}

func (s *store) UnseenReactions(ctx context.Context, id, author string) ([]*sessionsv1.Reacted, error) {
	if id == "" {
		return nil, nil
	}
	lineage, err := s.ResumeLineage(ctx, id)
	if err != nil || len(lineage) == 0 {
		return nil, err
	}
	listed, err := json.Marshal(lineage)
	if err != nil {
		return nil, err
	}
	author = strings.ToValidUTF8(author, "�")
	// Every user turn asks, and most find nothing, so a read by the index of the reactions not told comes first and a write follows only
	// when it finds one
	var pending bool
	err = s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message_reactions r JOIN messages m ON m.id = r.message_id
			WHERE r.session_id IN (SELECT value FROM json_each(?)) AND r.author = ? AND r.seen = 0 AND r.emoji <> ''
			AND (m.active = 1 OR m.compacted = 1))`, string(listed), author).Scan(&pending)
	})
	if err != nil || !pending {
		return nil, err
	}
	var out []*sessionsv1.Reacted
	var touched []string
	err = s.write(ctx, func(tx *sql.Tx) error {
		out, touched = nil, nil
		// The author's reactions not told yet, on the rows a resume of the session shows: a rewound row keeps its reactions untold
		rows, err := tx.QueryContext(ctx, `SELECT r.seq, r.session_id, m.id, m.role, r.emoji, COALESCE(m.content, '') FROM message_reactions r
			JOIN messages m ON m.id = r.message_id WHERE r.session_id IN (SELECT value FROM json_each(?)) AND r.author = ? AND r.seen = 0
			AND r.emoji <> '' AND (m.active = 1 OR m.compacted = 1) ORDER BY m.id, r.seq`, string(listed), author)
		if err != nil {
			return err
		}
		var seqs []int64
		err = func() error {
			defer rows.Close()
			for rows.Next() {
				var seq int64
				var session, roleText string
				r := &sessionsv1.Reacted{}
				if err := rows.Scan(&seq, &session, &r.Message, &roleText, &r.Emoji, &r.Text); err != nil {
					return err
				}
				r.Role = role(roleText)
				out, seqs = append(out, r), append(seqs, seq)
				if !slices.Contains(touched, session) {
					touched = append(touched, session)
				}
			}
			return rows.Err()
		}()
		if err != nil || len(seqs) == 0 {
			return err
		}
		marked, err := json.Marshal(seqs)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE message_reactions SET seen = 1 WHERE seq IN (SELECT value FROM json_each(?))`, string(marked)); err != nil {
			return err
		}
		if !slices.Contains(touched, id) {
			touched = append(touched, id)
		}
		return recordChanges(ctx, tx, touched...)
	})
	if err != nil {
		return nil, err
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return out, nil
}

// recordChanges notes in the changes table, inside the write, that the write changed what a display of each session shows, so watchers in
// other processes read the sessions again. A reaction changes no session row, so no trigger notes it
func recordChanges(ctx context.Context, tx *sql.Tx, ids ...string) error {
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO changes (writer, session_id, at) VALUES (`+writerFunction+`(), ?, ?)`, id, now()); err != nil {
			return err
		}
	}
	return nil
}
