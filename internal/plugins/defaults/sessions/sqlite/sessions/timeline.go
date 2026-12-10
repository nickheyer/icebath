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

// The timeline of a conversation and the page that starts at one of its prompts. The timeline lists the human prompts in display order. Of
// one session it lists the shown row of each slot of its user messages, and across a compression lineage the user messages the lineage
// rule shows, each at its place, the lowest slot among the rows of its message. A prompt is such a row with a preview that is not empty,
// and the preview is what the person sees of the turn they sent. A jump page holds the shown messages from one prompt on, with the count
// of those before it and of all of them, cut out of the list a display page reads. Every read runs over one view of the database. A jump
// lists its page before it reads the bodies, and keeps no row of the list whose predecessor is missing, so its page never holds a hole

const (
	// previewFunction is the SQL function of the store that returns the timeline preview of a stored user row from its content,
	// api_content, display_kind, summary and display_metadata columns
	previewFunction = "timeline_preview"
	// previewEllipsis ends a preview cut short: the one character of the horizontal ellipsis, U+2026
	previewEllipsis = string(rune(0x2026))
	// stableReads is how many times a jump lists its page and reads the bodies while writes keep removing listed rows between the two
	stableReads = 3
)

// noticePrompt matches the openings of the notices icebath sends the model as if from the user, whatever their case: what a background
// process or a watch on its output reports, and what a background subagent or a fan-out of subagents reports when it ends or fails. No
// person typed one of them. An opening that ends in a word ends where the text does or at a character that is no letter, digit or
// underscore of any script, so a prompt that only starts like a notice stays a prompt
var noticePrompt = regexp.MustCompile(`(?i)^\s*(?:\[IMPORTANT: Background process |\[IMPORTANT: \d+ background processes completed\.|` +
	`\[IMPORTANT: Watch patterns disabled for process |\[IMPORTANT: Watch-pattern (?:notifications resumed|overflow)(?:[^\pL\pN_]|$)|` +
	`\[Background process \S+ heartbeat #\d+:|\[ASYNC (?:DELEGATION )?(?:BATCH )?COMPLETE(?:[^\pL\pN_]|$)|` +
	`\[ASYNC DELEGATION TASK FAILED(?:[^\pL\pN_]|$)|` +
	`A background fan-out of \d+ subagent\(s\) you dispatched earlier has finished\.|A background fan-out unit you dispatched earlier |` +
	`A background subagent you dispatched earlier has finished\.)`)

// previewSpace reports whether a character parts the words of a preview: a space of any script, or one of the separators of files, groups,
// records and units, U+001C to U+001F, which count as spaces as well
func previewSpace(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// promptPreview returns what a timeline lists for a stored user row: what the person sees of the turn they sent, on one line, cut to
// sessions.PromptPreview characters with an ellipsis last. turnOf tells the turn the person sent from the rest, so the preview is empty
// for a summary handoff alone, a row with a display kind other than steer, a blank row and a nudge icebath sent as the user. It is empty
// too for a notice icebath sent as the user and for a steer row whose marks hold no words. A steer row that shows its marks shows the
// words between them, and a turn that ran a skill shows the skill's command and what the person asked of it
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

// registerTimeline makes previewFunction known to the driver once, before the store opens a connection whose reads call it
var registerTimeline = sync.OnceValue(func() error {
	return sqlite.RegisterDeterministicScalarFunction(previewFunction, 5, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: sqlText(args[0]), Sent: sqlText(args[1]), Display: sqlText(args[2]),
			Summary: sqlTrue(args[3])}
		// A message a pre_llm_call hook withheld previews what the user typed, as its transcript shows it
		lift(m, sqlText(args[4]))
		return promptPreview(m), nil
	})
})

// sqlText returns an SQL text or blob value as text, and an empty text for NULL and for a number
func sqlText(value driver.Value) string {
	switch v := value.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

// sqlTrue reports whether an SQL value is a number other than 0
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
			fmt.Sprintf("A page of the timeline holds from 1 to %d prompts.", sessions.TimelineLimit))
	}
	if after < 0 {
		return sessions.Timeline{}, fault.Refuse(fault.ReasonInvalidParams, "after", "The timeline cursor can't be below 0.")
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

// timelineIn reads one page of the timeline over one view of the database. A lineage of more than one session lists every prompt of the
// lineage and resumes after the prompt whose place is after. One session pages its prompts by slot inside SQLite, past the slot after,
// whether or not that slot still shows, since the slots of one session are its display order. The page probes one prompt past the limit
// to tell whether more follow, and the slot of its last prompt is the cursor of the next page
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

// resumeAt returns where a page of the prompts of a lineage starts: after the prompt whose place is after. 0, and a place the lineage no
// longer shows, start at the first prompt. A client merges the entries by message id, so starting over costs it a page, where a guess at
// the place could skip prompts for good
func resumeAt(prompts []sessions.TimelineEntry, after int64) int {
	if after == 0 {
		return 0
	}
	return slices.IndexFunc(prompts, func(e sessions.TimelineEntry) bool { return e.Slot == after }) + 1
}

// scanPrompt reads a timeline entry of a row that selects the id, the slot, the session id, the time, the display kind, the summary flag
// and the preview of a user row, then the extra columns. A time outside the trust window reads as the zero time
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

// segmentPrompts lists at most probe prompts of one session placed after the slot after, oldest first, and counts every prompt of the
// session, in one statement. The slots of the session's user messages come from the display page index, and the row of each is the first
// candidate of its slot there, the row the shown-row rule picks. SQLite computes the preview of each row once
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
		// No prompt lies past the cursor, so the count comes alone
		if err := q.QueryRowContext(ctx, prompts+`SELECT COUNT(*) FROM eligible`, id).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}

// lineagePrompts lists every prompt of a compression lineage in display order. It folds the state of every row of the lineage's sessions
// by the lineage rule, the fold a display page of the lineage reads, and then reads the user rows the fold shows, with their previews, by
// their ids. Each prompt carries the place of its message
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
	// A preview length of 0 would cut every long result to an empty text
	if previews != nil {
		if err := previews.Check(); err != nil {
			return nil, err
		}
	}
	if limit < 1 || limit > sessions.JumpLimit {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "limit",
			fmt.Sprintf("A page that starts at a prompt holds from 1 to %d messages.", sessions.JumpLimit))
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

// jumpList is the page a jump lists before it reads the bodies: the ids of the shown messages from the prompt on, in display order, the
// count of the shown messages before the prompt and the count of all of them. The place is the prompt's place, its slot in one session
// and the lowest slot of its message across a lineage
type jumpList struct {
	ids           []int64
	offset, total int
	place         int64
}

// jumpIn reads the page that starts at the prompt over one view of the database: out of the lineage rule's fold for a lineage of more than
// one session, else out of the display page index of the session. It lists the page and reads the listed rows, cut by the previews, and
// lists again, up to stableReads times, while a listed row is gone by the time its body is read. After the last try the page keeps the
// listed rows up to the first one gone, so it never holds a row without its predecessor. A prompt that is gone, or that is no shown human
// prompt of the session or its lineage, gives nil. The page's messages carry their reactions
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
	// The cursor names the prompt the way a display page names the message that starts it, so a Page before it ends right above the prompt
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

// foundRun returns the messages read for the listed ids up to the first id whose row was not read. found holds the rows read, in the order of
// the ids, without the ids whose rows are gone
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

// segmentJump lists the jump page of one session out of the display page index: at most limit slots from the prompt's slot on, the first
// candidate of each, with the counts of the slots before it and of all of them, read in one statement. It reports false when the row is
// not the shown row of a user message of the session with a preview, and when the listing starts at another row, which only a write
// between two statements of a view that is not pinned brings about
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

// lineageJump lists the jump page of a compression lineage out of the lineage rule's fold of the state of every row of its sessions, the
// fold a display page of the lineage cuts its pages from: at most limit messages from the prompt on, with the counts of the messages
// before it and of all of them. It reports false when the row is not a message the fold shows, not a user row, or a row without a preview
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
