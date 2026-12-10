package sessions

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Conversation timeline and prompt-jump queries. A timeline lists visible human prompts in display order across a single session or
// compression lineage, and a jump returns a contiguous page starting from a prompt within a consistent snapshot.

const (
	// previewFunction is the registered SQLite scalar function that extracts a single-line prompt preview.
	previewFunction = "timeline_preview"
	// previewEllipsis is the horizontal ellipsis rune appended to truncated previews.
	previewEllipsis = string(rune(0x2026))
	// stableReads limits retries when concurrent writes remove listed rows before their bodies are fetched.
	stableReads = 3
)

// noticePrompt matches synthetic user-role notices (background process updates, watch overflows, delegation results) so they are excluded
// from human prompt timelines. Non-word boundary checks preserve user prompts that merely start with similar text.
var noticePrompt = regexp.MustCompile(`(?i)^\s*(?:\[IMPORTANT: Background process |\[IMPORTANT: \d+ background processes completed\.|` +
	`\[IMPORTANT: Watch patterns disabled for process |\[IMPORTANT: Watch-pattern (?:notifications resumed|overflow)(?:[^\pL\pN_]|$)|` +
	`\[Background process \S+ heartbeat #\d+:|\[ASYNC (?:DELEGATION )?(?:BATCH )?COMPLETE(?:[^\pL\pN_]|$)|` +
	`\[ASYNC DELEGATION TASK FAILED(?:[^\pL\pN_]|$)|` +
	`A background fan-out of \d+ subagent\(s\) you dispatched earlier has finished\.|A background fan-out unit you dispatched earlier |` +
	`A background subagent you dispatched earlier has finished\.)`)

// previewSpace reports whether r separates tokens in a prompt preview (Unicode whitespace or ASCII separators U+001C..U+001F).
func previewSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// promptPreview returns a normalized single-line timeline preview (up to sessions.PromptPreview runes) for user-typed turns, or "" for
// synthetic notices, hidden messages, empty steers, nudges, and standalone handoff summaries.
func promptPreview(m *sessionsv1.Message) string {
	_, turn := turnOf(m)
	if turn == nil {
		return ""
	}
	text := turn.GetText()
	if m.GetDisplay() == steerDisplay {
		if words, marked := contexts.SteerText(text); marked {
			text = words
		}
	}
	if described, ok := sessions.DescribeSkill(text, " "); ok && described != "" {
		text = described
	}
	text = strings.Join(strings.FieldsFunc(text, previewSpace), " ")
	if text == "" || noticePrompt.MatchString(text) {
		return ""
	}
	return strs.Fit(text, sessions.PromptPreview, previewEllipsis)
}

// registerTimeline registers previewFunction once with the SQLite driver before connections open.
var registerTimeline = sync.OnceValue(func() error {
	return sqlite.RegisterDeterministicScalarFunction(previewFunction, 5, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: sqlText(args[0]), Sent: sqlText(args[1]), Display: sqlText(args[2]),
			Summary: sqlTrue(args[3])}
		// Restore original user prompt when a pre_llm_call hook withheld or altered it.
		lift(m, sqlText(args[4]))
		return promptPreview(m), nil
	})
})

// sqlText converts a SQLite text or blob value to string, returning "" for NULL or numeric values.
func sqlText(value driver.Value) string {
	switch v := value.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

// sqlTrue reports whether a SQLite numeric value is non-zero.
func sqlTrue(value driver.Value) bool {
	switch v := value.(type) {
	case int64:
		return v != 0
	case float64:
		return v != 0
	}
	return false
}

func (s *store) Timeline(ctx context.Context, id string, limit int, after int64) (sessions.Timeline, error) {
	if limit < 1 || limit > sessions.TimelineLimit {
		return sessions.Timeline{}, fault.Refuse(fault.ReasonInvalidParams, "limit",
			fmt.Sprintf("Timeline page size must be between 1 and %d prompts.", sessions.TimelineLimit))
	}
	if after < 0 {
		return sessions.Timeline{}, fault.Refuse(fault.ReasonInvalidParams, "after", "Timeline cursor must be 0 or greater.")
	}
	var out sessions.Timeline
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			out, err = timelineIn(ctx, q, id, limit, after)
			return err
		})
		if err != nil {
			return sessions.Timeline{}, err
		}
		if held {
			break
		}
	}
	return out, nil
}

// timelineIn reads one timeline page within a snapshot. Multi-segment lineages fold all segments and resume after the slot matching after;
// single-segment sessions page directly by slot in SQLite. Probes limit+1 rows to detect More and sets Next to the last entry's slot.
func timelineIn(ctx context.Context, q querier, id string, limit int, after int64) (sessions.Timeline, error) {
	lineage, err := resumeLineage(ctx, q, id)
	if err != nil {
		return sessions.Timeline{}, err
	}
	out := sessions.Timeline{Limit: limit, After: after}
	var rows []sessions.TimelineEntry
	if len(lineage) > 1 {
		prompts, err := lineagePrompts(ctx, q, lineage)
		if err != nil {
			return sessions.Timeline{}, err
		}
		out.Total = len(prompts)
		rows = prompts[resumeAt(prompts, after):]
		rows = rows[:min(len(rows), limit+1)]
	} else {
		rows, out.Total, err = segmentPrompts(ctx, q, id, after, limit+1)
		if err != nil {
			return sessions.Timeline{}, err
		}
	}
	out.More = len(rows) > limit
	out.Entries = rows[:min(len(rows), limit)]
	out.Returned = len(out.Entries)
	if out.More {
		out.Next = out.Entries[len(out.Entries)-1].Slot
	}
	return out, nil
}

// resumeAt returns the starting slice index after the prompt at slot after, falling back to 0 if after is 0 or no longer visible so
// clients never skip prompts.
func resumeAt(prompts []sessions.TimelineEntry, after int64) int {
	if after == 0 {
		return 0
	}
	return slices.IndexFunc(prompts, func(e sessions.TimelineEntry) bool { return e.Slot == after }) + 1
}

// scanPrompt scans standard timeline entry columns followed by any extra destination pointers, clearing untrusted timestamps.
func scanPrompt(row scanner, extra ...any) (sessions.TimelineEntry, error) {
	e := sessions.TimelineEntry{Role: sessionsv1.Role_ROLE_USER}
	var at float64
	var summary int
	if err := row.Scan(append([]any{&e.Message, &e.Slot, &e.Session, &at, &e.Display, &summary, &e.Preview}, extra...)...); err != nil {
		return sessions.TimelineEntry{}, err
	}
	e.Summary = summary != 0
	if sessions.Trusted(at) {
		e.Time = fromSeconds(at)
	}
	return e, nil
}

// segmentPrompts queries up to probe visible prompts in a single session after slot after, along with the total prompt count.
func segmentPrompts(ctx context.Context, q querier, id string, after int64, probe int) ([]sessions.TimelineEntry, int, error) {
	prompts := `WITH slots AS MATERIALIZED (SELECT COALESCE(display_slot, id) AS slot FROM messages WHERE session_id = ?1 AND role = 'user'
			AND ` + displayable("messages") + ` GROUP BY COALESCE(display_slot, id)),
		picked AS MATERIALIZED (SELECT slots.slot, (SELECT candidate.id FROM messages candidate WHERE candidate.session_id = ?1
			AND COALESCE(candidate.display_slot, candidate.id) = slots.slot AND ` + displayable("candidate") + `
			ORDER BY candidate.active DESC, candidate.id DESC LIMIT 1) AS id FROM slots),
		prompts AS MATERIALIZED (SELECT m.id, picked.slot, m.session_id, m.timestamp, COALESCE(m.display_kind, '') AS display, m.summary,
			` + previewFunction + `(m.content, m.api_content, m.display_kind, m.summary, m.display_metadata) AS preview FROM picked
			JOIN messages m ON m.id = picked.id WHERE m.role = 'user'),
		eligible AS MATERIALIZED (SELECT * FROM prompts WHERE preview <> '') `
	rows, err := q.QueryContext(ctx, prompts+`SELECT id, slot, session_id, timestamp, display, summary, preview, (SELECT COUNT(*) FROM eligible)
		FROM eligible WHERE slot > ?2 ORDER BY slot LIMIT ?3`, id, after, probe)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []sessions.TimelineEntry
	total := 0
	for rows.Next() {
		e, err := scanPrompt(rows, &total)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) == 0 {
		// No prompts exist past the cursor; query the total count separately.
		if err := q.QueryRowContext(ctx, prompts+`SELECT COUNT(*) FROM eligible`, id).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// lineagePrompts returns all visible prompts across a multi-segment compression lineage in display order.
func lineagePrompts(ctx context.Context, q querier, segments []string) ([]sessions.TimelineEntry, error) {
	states, err := lineageStates(ctx, q, segments, "")
	if err != nil {
		return nil, err
	}
	folded := shown(states, shownFold{Removed: true})
	ids := make([]int64, len(folded))
	for i, row := range folded {
		ids[i] = row.Message.GetId()
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id, 0, session_id, timestamp, COALESCE(display_kind, ''), summary, `+previewFunction+`(content,
		api_content, display_kind, summary, display_metadata) FROM messages WHERE id IN (SELECT value FROM json_each(?)) AND role = 'user'`,
		string(listed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]sessions.TimelineEntry{}
	for rows.Next() {
		e, err := scanPrompt(rows)
		if err != nil {
			return nil, err
		}
		byID[e.Message] = e
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []sessions.TimelineEntry
	for _, row := range folded {
		if e, ok := byID[row.Message.GetId()]; ok && e.Preview != "" {
			e.Slot = row.Slot
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *store) Jump(ctx context.Context, id string, message int64, limit int, previews *sessions.Previews) (*sessions.PromptPage, error) {
	// Reject zero preview lengths so long results are not truncated to empty strings.
	if previews != nil {
		if err := previews.Check(); err != nil {
			return nil, err
		}
	}
	if limit < 1 || limit > sessions.JumpLimit {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "limit",
			fmt.Sprintf("Jump page size must be between 1 and %d messages.", sessions.JumpLimit))
	}
	if message <= 0 {
		return nil, nil
	}
	var page *sessions.PromptPage
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			page, err = jumpIn(ctx, q, id, message, limit, previews)
			return err
		})
		if err != nil {
			return nil, err
		}
		if held {
			break
		}
	}
	return page, nil
}

// jumpList holds the message ids, offset, total count, and prompt slot for a jump query before bodies are fetched.
type jumpList struct {
	ids           []int64
	offset, total int
	place         int64
}

// jumpIn reads a display-ordered page starting at message, retrying up to stableReads times if concurrent writes delete listed rows, and
// trimming at the first gap. Returns nil if message is missing or not a visible human prompt.
func jumpIn(ctx context.Context, q querier, id string, message int64, limit int, previews *sessions.Previews) (*sessions.PromptPage, error) {
	lineage, err := resumeLineage(ctx, q, id)
	if err != nil {
		return nil, err
	}
	var listed jumpList
	var found []*sessionsv1.Message
	for range stableReads {
		var prompt bool
		if len(lineage) > 1 {
			listed, prompt, err = lineageJump(ctx, q, lineage, message, limit)
		} else {
			listed, prompt, err = segmentJump(ctx, q, id, message, limit)
		}
		if err != nil || !prompt {
			return nil, err
		}
		if found, err = previewByIDs(ctx, q, listed.ids, previews); err != nil {
			return nil, err
		}
		if len(found) == len(listed.ids) {
			break
		}
	}
	found = foundRun(listed.ids, found)
	if len(found) == 0 {
		return nil, nil
	}
	if err := reacted(ctx, q, found); err != nil {
		return nil, err
	}
	page := &sessions.PromptPage{Messages: found, Message: message, Limit: limit, Returned: len(found), Offset: listed.offset, Total: listed.total,
		Older: listed.offset > 0, Newer: listed.offset+len(found) < listed.total}
	// Cursor points at the prompt so a preceding Page ends just before it.
	if page.Older {
		root := id
		if len(lineage) > 0 {
			root = lineage[0]
		}
		next := sessions.CursorFor(listed.place, listed.place, sessions.Display, root)
		page.Next = &next
	}
	return page, nil
}

// foundRun returns the contiguous prefix of found matching ids from the start, preventing gaps.
func foundRun(ids []int64, found []*sessionsv1.Message) []*sessionsv1.Message {
	n := 0
	for _, id := range ids {
		if n == len(found) || found[n].GetId() != id {
			break
		}
		n++
	}
	return found[:n]
}

// segmentJump lists up to limit displayed rows in one session starting at message, returning false if message is missing or not a prompt.
func segmentJump(ctx context.Context, q querier, id string, message int64, limit int) (jumpList, bool, error) {
	var slot int64
	var preview string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(m.display_slot, m.id), `+previewFunction+`(m.content, m.api_content, m.display_kind, m.summary,
		m.display_metadata) FROM messages m WHERE m.id = ? AND m.session_id = ? AND m.role = 'user' AND `+shownRow("m"), message, id).Scan(&slot, &preview)
	if errors.Is(err, sql.ErrNoRows) {
		return jumpList{}, false, nil
	}
	if err != nil || preview == "" {
		return jumpList{}, false, err
	}
	rows, err := q.QueryContext(ctx, `WITH slots AS MATERIALIZED (SELECT COALESCE(display_slot, id) AS slot FROM messages WHERE session_id = ?1
			AND `+displayable("messages")+` GROUP BY COALESCE(display_slot, id)),
		page AS (SELECT slot FROM slots WHERE slot >= ?2 ORDER BY slot LIMIT ?3)
		SELECT (SELECT COUNT(*) FROM slots), (SELECT COUNT(*) FROM slots WHERE slot < ?2), (SELECT candidate.id FROM messages candidate
			WHERE candidate.session_id = ?1 AND COALESCE(candidate.display_slot, candidate.id) = page.slot AND `+displayable("candidate")+`
			ORDER BY candidate.active DESC, candidate.id DESC LIMIT 1)
		FROM page ORDER BY page.slot`, id, slot, limit)
	if err != nil {
		return jumpList{}, false, err
	}
	defer rows.Close()
	var listed jumpList
	for rows.Next() {
		var row int64
		if err := rows.Scan(&listed.total, &listed.offset, &row); err != nil {
			return jumpList{}, false, err
		}
		listed.ids = append(listed.ids, row)
	}
	if err := rows.Err(); err != nil {
		return jumpList{}, false, err
	}
	listed.place = slot
	return listed, len(listed.ids) > 0 && listed.ids[0] == message, nil
}

// lineageJump lists up to limit displayed rows across a compression lineage starting at message, returning false if not a visible prompt.
func lineageJump(ctx context.Context, q querier, segments []string, message int64, limit int) (jumpList, bool, error) {
	states, err := lineageStates(ctx, q, segments, "")
	if err != nil {
		return jumpList{}, false, err
	}
	folded := shown(states, shownFold{Removed: true})
	at := slices.IndexFunc(folded, func(row placedRow) bool { return row.Message.GetId() == message })
	if at < 0 {
		return jumpList{}, false, nil
	}
	var preview string
	err = q.QueryRowContext(ctx, `SELECT `+previewFunction+`(content, api_content, display_kind, summary, display_metadata) FROM messages
		WHERE id = ? AND role = 'user'`, message).Scan(&preview)
	if errors.Is(err, sql.ErrNoRows) {
		return jumpList{}, false, nil
	}
	if err != nil || preview == "" {
		return jumpList{}, false, err
	}
	listed := jumpList{offset: at, total: len(folded), place: folded[at].Slot}
	for _, row := range folded[at:min(len(folded), at+limit)] {
		listed.ids = append(listed.ids, row.Message.GetId())
	}
	return listed, true, nil
}
