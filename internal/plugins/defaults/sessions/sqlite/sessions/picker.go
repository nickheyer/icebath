package sessions

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The reads behind the session picker and the lookups beside it: the sessions of a workspace, the facts a picker row shows, the session
// that holds each conversation now and the sessions of one subagent

// pickerReplyRows is how many of a session's newest assistant rows with text the picker reads for the latest reply a person is shown
const pickerReplyRows = 8

func (s *store) InWorkspace(ctx context.Context, ids []string, workspace string) ([]string, error) {
	if len(ids) == 0 || strings.TrimSpace(workspace) == "" {
		return nil, nil
	}
	// A folder matches itself and every folder under it with either separator. A workspace of separators alone is the root of its disk,
	// which every path under it starts with
	prefix := strings.TrimRight(workspace, `/\`)
	under, beside := escapeLike(prefix)+"/%", escapeLike(prefix)+`\\%`
	if prefix == "" {
		prefix = workspace
		under = escapeLike(workspace) + "%"
		beside = under
	}
	asked, err := storedIDs(ids)
	if err != nil {
		return nil, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?1)) AND (git_repo_root = ?2
		OR (COALESCE(git_repo_root, '') = '' AND (cwd = ?2 OR cwd LIKE ?3 ESCAPE '\' OR cwd LIKE ?4 ESCAPE '\')))`, asked, prefix, under, beside)
	if err != nil {
		return nil, err
	}
	matched, err := collect(rows)
	if err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, id := range matched {
		in[id] = true
	}
	var out []string
	for _, id := range ids {
		if in[id] {
			out = append(out, id)
			delete(in, id)
		}
	}
	return out, nil
}

func (s *store) Picker(ctx context.Context, roots, segments, replies []string) (sessions.PickerFacts, error) {
	facts := sessions.PickerFacts{Roots: map[string]sessions.PickerRoot{}, Segments: map[string]sessions.PickerSegment{}, Replies: map[string]string{}}
	err := s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		if err := pickerRoots(ctx, tx, roots, facts.Roots); err != nil {
			return err
		}
		if err := pickerSegments(ctx, tx, segments, facts.Segments); err != nil {
			return err
		}
		for _, id := range slices.Compact(slices.Sorted(slices.Values(replies))) {
			reply, found, err := pickerReply(ctx, tx, id)
			if err != nil {
				return err
			}
			if found {
				facts.Replies[id] = reply
			}
		}
		return nil
	})
	if err != nil {
		return sessions.PickerFacts{}, err
	}
	return facts, nil
}

// pickerRoots reads into the map where each session with one of the ids was opened: its working directory and git repo root
func pickerRoots(ctx context.Context, q querier, ids []string, into map[string]sessions.PickerRoot) error {
	if len(ids) == 0 {
		return nil
	}
	asked, err := storedIDs(ids)
	if err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(cwd, ''), COALESCE(git_repo_root, '') FROM sessions WHERE id IN (SELECT value FROM json_each(?))`,
		asked)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var root sessions.PickerRoot
		if err := rows.Scan(&id, &root.Directory, &root.GitRoot); err != nil {
			return err
		}
		into[id] = root
	}
	return rows.Err()
}

// pickerSegments reads into the map the picker columns of each session with one of the ids: the preview a listing shows, the git branch,
// the pin and how recently the session was active, the zero time when no time of the session is trusted
func pickerSegments(ctx context.Context, q querier, ids []string, into map[string]sessions.PickerSegment) error {
	if len(ids) == 0 {
		return nil
	}
	asked, err := storedIDs(ids)
	if err != nil {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT s.id, COALESCE(s.git_branch, ''), s.pinned, `+previewSQL("s")+`, `+pickerActive("s")+`
		FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?))`, asked)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, raw string
		var pinned int
		var active sql.NullFloat64
		var segment sessions.PickerSegment
		if err := rows.Scan(&id, &segment.Branch, &pinned, &raw, &active); err != nil {
			return err
		}
		segment.Preview, segment.Pinned = preview(raw), pinned != 0
		if active.Valid {
			segment.Active = fromSeconds(active.Float64)
		}
		into[id] = segment
	}
	return rows.Err()
}

// pickerActive returns the SQL expression for how recently the session under the alias was active, by the rule of LastActive: the later of
// its activity time and the time of its newest stored message, each counted only when it lies in the trust window, else its start when
// that lies in the window, and NULL when no time does
func pickerActive(alias string) string {
	return `COALESCE((SELECT MAX(act.v) FROM (SELECT ` + alias + `.last_activity_at AS v UNION ALL SELECT (SELECT MAX(m.timestamp) FROM messages m
		WHERE m.session_id = ` + alias + `.id AND ` + trusted("m.timestamp") + `)) AS act WHERE ` + trusted("act.v") + `),
		CASE WHEN ` + trusted(alias+".started_at") + ` THEN ` + alias + `.started_at END)`
}

// pickerReply returns, shaped as a preview, the newest reply of the session that a display read shows with text, among its newest
// assistant rows that a person is shown: live or folded by a compaction in place, with text, and neither hidden nor the notice of a failed
// turn. A reply that calls tools counts with the text a display read shows of it, so a bare tool marker shows nothing (unmarked). It
// reports false when none of those rows shows any text
func pickerReply(ctx context.Context, q querier, id string) (string, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT content, COALESCE(api_content, ''), summary, COALESCE(tool_calls, '') FROM messages WHERE session_id = ?
		AND role = 'assistant' AND `+displayable("messages")+` AND content IS NOT NULL AND content <> ''
		AND COALESCE(display_kind, '') NOT IN ('hidden', ?) ORDER BY id DESC LIMIT ?`, id, ledgerFailedTurn, pickerReplyRows)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
		var summary int
		var calls string
		if err := rows.Scan(&m.Text, &m.Sent, &summary, &calls); err != nil {
			return "", false, err
		}
		m.Summary, m.ToolCalls = summary != 0, decodeCalls(calls)
		unmarked([]*sessionsv1.Message{m})
		if text := replyPreview(replyShown(m), len(m.GetToolCalls()) > 0); text != "" {
			return text, true, nil
		}
	}
	return "", false, rows.Err()
}

// replyPreview shapes the text a reply shows as a preview. A reply that calls tools is work in progress and never a handoff, so its text is
// shaped whole even when it opens the way a summary does, which the preview of any other text leaves out
func replyPreview(text string, calls bool) string {
	if calls && sessions.IsSummary(text) {
		return strs.Line(text)
	}
	return preview(text)
}

// replyShown returns the text a display read shows of a stored assistant reply: its own text, or for a reply that carries a summary
// handoff the text the handoff wraps, and nothing for a handoff alone
func replyShown(m *sessionsv1.Message) string {
	if !contexts.IsSummary(m) {
		return m.GetText()
	}
	if unwrapped := contexts.Unwrap(m); unwrapped != nil {
		return contexts.Text(unwrapped)
	}
	return ""
}

func (s *store) Segments(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	asked, err := storedIDs(ids)
	if err != nil {
		return nil, err
	}
	err = s.ledgerSnapshot(ctx, func(tx *sql.Tx) error {
		// The receipt of a local conversation is found by its own id, and its target column comes before the settings frozen with it, so
		// the read never loads them
		found, err := segmentFacts(ctx, tx, asked)
		if err != nil {
			return err
		}
		for _, fact := range found {
			switch {
			case fact.target != "":
				out[fact.id] = fact.target
			case fact.reason == sessions.EndCompression:
				tip, err := tipOn(ctx, tx, fact.id)
				if err != nil {
					return err
				}
				out[fact.id] = tip
			default:
				out[fact.id] = fact.id
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// segmentFact is what Segments reads of one session: its id, its end reason and the session its local receipt names, empty without one
type segmentFact struct {
	id, reason, target string
}

// segmentFactsQuery reads the segment facts of the sessions whose ids the parameter holds as a JSON list. The receipt of each is found by
// its primary key, the session's own id
const segmentFactsQuery = `SELECT s.id, COALESCE(s.end_reason, ''),
	COALESCE((SELECT NULLIF(r.target_id, '') FROM session_receipts r WHERE r.session_id = s.id), '')
	FROM sessions s WHERE s.id IN (SELECT value FROM json_each(?))`

// segmentFacts reads the segment facts of the sessions whose ids are in asked
func segmentFacts(ctx context.Context, q querier, asked string) ([]segmentFact, error) {
	rows, err := q.QueryContext(ctx, segmentFactsQuery, asked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []segmentFact
	for rows.Next() {
		var fact segmentFact
		if err := rows.Scan(&fact.id, &fact.reason, &fact.target); err != nil {
			return nil, err
		}
		out = append(out, fact)
	}
	return out, rows.Err()
}

func (s *store) SubagentSessions(ctx context.Context, subagent string) ([]string, error) {
	if subagent == "" {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions WHERE source = ? AND subagent_id = ? ORDER BY started_at DESC, id DESC`,
		sessions.SourceSubagent, subagent)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}
