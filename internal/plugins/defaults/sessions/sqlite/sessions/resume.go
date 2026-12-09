package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The replay reads. A replay reads the session alone, or with its lineage the sessions of its resume lineage, root first, which
// ResumeLineage lists. The lineage of a session never changes once the session exists, since only its ancestors and their compression
// ends decide it, so it is read before the rows and the rows of every segment are read over one view of the database

func (s *store) ConversationGeneration(ctx context.Context, source, key string) (int64, error) {
	// The generation is kept under the trimmed parts, the way the end that moves it writes them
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
			// The model's history comes with its role order mended the way a resume mends it before the model reads it, so a durable pair of
			// user rows never reaches a provider, while the stored rows and the display keep every message as stored (upstream
			// get_resume_conversations reads the model's history with repair_alternation)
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
	// One statement reads the active rows of the segments and the sum of their revisions: the transcript revision that every row edit
	// moves, and the reaction tally that every reaction write moves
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
		return 0, fault.Refuse(fault.ReasonInvalidParams, "limit", "The resume limit can't be below 0.")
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
	// The rows a resume loads: with tip the active rows of the session, else one for each message the display of the resume lineage shows.
	// That is a uid with a row a user can be shown whose newest row, among those rows and the rows taken back, was not taken back, which is
	// the rule shown folds the display by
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
	// The count stops one row past the limit, and a bound past the largest number counts every row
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
	// The refusal tells the whole size of what a resume would load, so the session is counted to its end
	if n, err = count(-1); err != nil {
		return 0, err
	}
	// The refusal names the scope it counted: the tip segment alone, or the lineage a display shows (upstream assert_resume_safe)
	if tip {
		return n, &sessions.ResumeTooLarge{Count: n, Limit: limit, Scope: sessions.ScopeTip}
	}
	return n, sessions.TooLong(n, limit)
}

// replaySegments returns the sessions a replay of the session reads, oldest first: the session alone, or with lineage its resume lineage.
// A session the store does not have reads as itself, which holds no rows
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

// replayRows reads the rows of the view over the segments in replay order through q. The display view folds the rows of every segment by
// the lineage rule: one row for each message uid, its newest candidate at the place of the lowest slot of the uid, and nothing for a
// message whose newest row of any kind was taken back. Each message it shows carries its reactions. The model view reads the active rows
// in id order, and over several segments a message that a continuation carried reads only as its copies in the latest segment that holds
// it. The view of every row reads every row in id order. Each user and assistant message reads with the text a load reads (loadedView),
// and a bare tool marker as the text of an assistant message reads as no text (unmarked)
func replayRows(ctx context.Context, q querier, segments []string, view sessions.View) ([]*sessionsv1.Message, error) {
	listed, err := json.Marshal(segments)
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	if view == sessions.Display {
		// The ids are selected on the session index first and the rows fetched by id, so the rows of several sessions come in id order
		// without a sort that would copy every row into a temporary b-tree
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

// loadedView gives each user and assistant message the text a replay loads, the way a load of the transcript compares it (loadedText):
// without recalled memory that a model echoed into it and without the spaces around it. A message whose text this changes loses its
// version, as a message whose body a read changed does, and its stored row keeps its text (upstream _rows_to_conversation reads every
// row through _loaded_view_content)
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

// unmarked blanks the text of each assistant message with tool calls whose whole text is a bare tool marker such as [memory], which the
// tool-call template of a local model can leave as a reply: replayed, the marker teaches the model to write it again. The tool calls stay
// paired with their results, and the stored row keeps its text, so the message loses its version, as a message whose body a read changed
// does
func unmarked(messages []*sessionsv1.Message) {
	for _, m := range messages {
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 && staleMarker.MatchString(strings.TrimSpace(m.GetText())) {
			m.Text, m.Version = "", ""
		}
	}
}
