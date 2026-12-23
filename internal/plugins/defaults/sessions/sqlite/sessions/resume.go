package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Replay and resume queries read either a single session or its root-first lineage over one snapshot.

func (s *store) ConversationGeneration(ctx context.Context, source, key string) (int64, error) {
	// Lookup uses trimmed surface and session key matching End/Delete updates.
	source, key = strings.TrimSpace(source), strings.TrimSpace(key)
	if source == "" || key == "" {
		return 0, nil
	}
	var generation int64
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		err := db.QueryRowContext(ctx, `SELECT generation FROM conversation_generations WHERE source = ? AND session_key = ?`, source, key).
			Scan(&generation)
		if errors.Is(err, sql.ErrNoRows) {
			generation = 0
			return nil
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return max(generation, 0), nil
}

func (s *store) Conversation(ctx context.Context, id string, view sessions.View, lineage bool) ([]*sessionsv1.Message, error) {
	segments, err := s.replaySegments(ctx, id, lineage)
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = replayRows(ctx, q, segments, view)
			return err
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return out, nil
}

func (s *store) Resume(ctx context.Context, id string) ([]*sessionsv1.Message, []*sessionsv1.Message, error) {
	segments, err := s.replaySegments(ctx, id, true)
	if err != nil {
		return nil, nil, err
	}
	var model, display []*sessionsv1.Message
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			if model, err = replayRows(ctx, q, []string{id}, sessions.Model); err != nil {
				return err
			}
			// Repair role alternation on model history before replay while keeping display messages as stored.
			model = alternated(model)
			display, err = replayRows(ctx, q, segments, sessions.Display)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		if held {
			break
		}
	}
	return model, display, nil
}

func (s *store) ConversationMark(ctx context.Context, id string, lineage bool) (sessions.ConversationMark, error) {
	segments, err := s.replaySegments(ctx, id, lineage)
	if err != nil {
		return sessions.ConversationMark{}, err
	}
	listed, err := json.Marshal(segments)
	if err != nil {
		return sessions.ConversationMark{}, err
	}
	// Read segment active count, max message ID, and summed transcript/reaction revisions in a single query.
	mark := sessions.ConversationMark{Lineage: segments}
	err = s.readRetrying(ctx, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0), (SELECT COALESCE(SUM(transcript_revision), 0) FROM sessions
			WHERE id IN (SELECT value FROM json_each(?1))) + `+reactionTally+` FROM messages WHERE session_id IN (SELECT value FROM json_each(?1))
			AND active = 1`, string(listed)).Scan(&mark.Active, &mark.Last, &mark.Revision)
	})
	if err != nil {
		return sessions.ConversationMark{}, err
	}
	return mark, nil
}

func (s *store) ResumeSize(ctx context.Context, id string, limit int64, tip bool) (int64, error) {
	if limit < 0 {
		return 0, fault.Refuse(fault.ReasonInvalidParams, "limit", "Resume limit must be >= 0.")
	}
	if limit == 0 {
		return 0, nil
	}
	segments := []string{id}
	if !tip {
		var err error
		if segments, err = s.replaySegments(ctx, id, true); err != nil {
			return 0, err
		}
	}
	listed, err := json.Marshal(segments)
	if err != nil {
		return 0, err
	}
	// Count either active rows on the tip segment or folded displayable messages across the resume lineage.
	counted := `SELECT COUNT(*) FROM (SELECT 1 FROM messages WHERE session_id IN (SELECT value FROM json_each(?1)) AND active = 1 LIMIT ?2)`
	if !tip {
		counted = `SELECT COUNT(*) FROM (SELECT 1 FROM messages WHERE session_id IN (SELECT value FROM json_each(?1)) AND (` +
			displayable("messages") + ` OR (active = 0 AND compacted = 0)) GROUP BY message_uid HAVING SUM(` + displayable("messages") + `) > 0
			AND COALESCE(MAX(CASE WHEN active = 0 AND compacted = 0 THEN id END), 0) < MAX(id) LIMIT ?2)`
	}
	count := func(bound int64) (int64, error) {
		var n int64
		err := s.readRetrying(ctx, func(db *sql.DB) error {
			return db.QueryRowContext(ctx, counted, string(listed), bound).Scan(&n)
		})
		return n, err
	}
	// Query limit+1 rows first to detect overflow cheaply; overflow triggers a full count.
	bound := limit + 1
	if bound < 0 {
		bound = -1
	}
	n, err := count(bound)
	if err != nil {
		return 0, err
	}
	if n <= limit {
		return n, nil
	}
	if n, err = count(-1); err != nil {
		return 0, err
	}
	// Report whether the overflow check covered only the tip segment or the full lineage.
	if tip {
		return n, &sessions.ResumeTooLarge{Count: n, Limit: limit, Scope: sessions.ScopeTip}
	}
	return n, sessions.TooLong(n, limit)
}

// replaySegments returns ordered session IDs to replay for id (either [id] or its full resume lineage, oldest first).
func (s *store) replaySegments(ctx context.Context, id string, lineage bool) ([]string, error) {
	if !lineage || id == "" {
		return []string{id}, nil
	}
	segments, err := s.ResumeLineage(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(segments) == 0 {
		return []string{id}, nil
	}
	return segments, nil
}

// replayRows queries segments for the requested view, folds display rows or deduplicates carried copies across segments,
// attaches reactions, strips recalled-memory wrappers, and clears bare tool-call markers on assistant messages.
func replayRows(ctx context.Context, q querier, segments []string, view sessions.View) ([]*sessionsv1.Message, error) {
	listed, err := json.Marshal(segments)
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	if view == sessions.Display {
		// Filter IDs on the session index before fetching rows so multi-session results preserve ID order without a temp B-tree sort.
		rows, err := placedRows(ctx, q, `SELECT `+placedColumns+` FROM messages WHERE id IN (SELECT id FROM messages WHERE session_id IN
			(SELECT value FROM json_each(?)) AND (`+displayable("messages")+` OR (active = 0 AND compacted = 0))) ORDER BY id`, string(listed))
		if err != nil {
			return nil, err
		}
		for _, row := range shown(rows, shownFold{Removed: true}) {
			out = append(out, row.Message)
		}
		if err := reacted(ctx, q, out); err != nil {
			return nil, err
		}
	} else {
		rows, err := q.QueryContext(ctx, `SELECT session_id, `+messageColumns+` FROM messages WHERE id IN (SELECT id FROM messages WHERE session_id IN
			(SELECT value FROM json_each(?))`+visible(view)+`) ORDER BY id`, string(listed))
		if err != nil {
			return nil, err
		}
		if out, err = latestCopies(rows, segments, view == sessions.Model && len(segments) > 1); err != nil {
			return nil, err
		}
	}
	loadedView(out)
	unmarked(out)
	return out, nil
}

// loadedView applies loadedText normalization to user and assistant messages, clearing Version when modified in memory.
func loadedView(messages []*sessionsv1.Message) {
	for _, m := range messages {
		if r := m.GetRole(); r != sessionsv1.Role_ROLE_USER && r != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		if text := loadedText(m); text != m.GetText() {
			m.Text, m.Version = text, ""
		}
	}
}

// unmarked clears bare tool-call marker text (e.g. [memory]) on assistant messages with tool calls
// so the marker is not echoed into subsequent model turns; Version is cleared to mark the message modified in memory.
func unmarked(messages []*sessionsv1.Message) {
	for _, m := range messages {
		if contexts.Marked(m) {
			m.Text, m.Version = "", ""
		}
	}
}
