package sessions

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The proofs a compaction runs before it folds a transcript (upstream coverage.py): which stored messages the compressor held, which of
// the messages stored while the summary was made the compacted messages carry already, so none of them is stored twice, and which stored
// messages the repair of alternating messages merged into a held message or dropped behind one. A compaction that can't prove what the
// compressor held falls back to its watermark, which folds every message the compressor could have read.
//
// Two writers mark held messages: the store's history read that mends the role order for a worker, and the context compressor. The first
// records and joins the texts of the messages, the second the texts the model reads, so a record of a stored message matches either.

// rowIdentity is what names a stored message among the rows of its session: its role, its text as insert stores it, the pictures and
// videos it carries beside the text, the call id it answers and its tool calls (upstream _row_identity, whose content holds the text and
// the pictures)
type rowIdentity struct {
	role   sessionsv1.Role
	text   string
	media  string
	callID string
	calls  string
}

// identify returns the identity of the message
func identify(m *sessionsv1.Message) rowIdentity {
	return rowIdentity{role: m.GetRole(), text: storedText(m.GetText()), media: mediaKey(m.GetMedia()), callID: m.GetToolCallId(),
		calls: callsKey(m.GetToolCalls())}
}

// mediaKey returns one text for the pictures and videos of a message that two lists share only when they hold the same items in the same
// order, each by its type and a digest of its bytes. No media give an empty text
func mediaKey(media []*sessionsv1.Media) string {
	var b strings.Builder
	for _, item := range media {
		sum := sha256.Sum256(item.GetData())
		b.WriteString(strconv.Quote(item.GetMimeType()))
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()
}

// storedText returns the text as a row keeps it, with the bytes that are no UTF-8 made the replacement character, so a message and the
// row read back from it compare equal
func storedText(text string) string {
	return strings.ToValidUTF8(text, "�")
}

// modelText returns the text the model reads of the message, as a row keeps it: the exact text sent when it differed from the text, else
// the text. The compressor rewrites this text of a message it keeps, and never the text the user sees
func modelText(m *sessionsv1.Message) string {
	return storedText(contexts.Text(m))
}

// callsKey returns one text for the tool calls that two lists of calls share only when they hold the same calls in the same order, each by
// its id, name and arguments as insert stores them. No calls give an empty text
func callsKey(calls []*sessionsv1.ToolCall) string {
	var b strings.Builder
	for _, call := range calls {
		for _, field := range []string{call.GetId(), call.GetName(), call.GetArguments()} {
			b.WriteString(strconv.Quote(storedText(field)))
		}
	}
	return b.String()
}

// heldPersisted reports whether a held message without a row id came from the store: it carries the version a read of its row gave it,
// which the repair of alternating messages takes away from a message whose stored body it changed (upstream _DB_PERSISTED_MARKER)
func heldPersisted(m *sessionsv1.Message) bool {
	return m.GetVersion() != ""
}

// spaceRune reports whether the rune is white space to the comparisons of a compaction: Unicode white space and the four separators from
// U+001C to U+001F, the set upstream strips
func spaceRune(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// blankText reports whether the text holds nothing but white space
func blankText(text string) bool {
	return strings.TrimFunc(text, spaceRune) == ""
}

// holdsAsBlock reports whether inner sits in outer as whole lines: an occurrence with nothing but white space between it and the line
// edges on both sides. The compressor adds only whole blocks around the text of a message it keeps, such as a header, markers or a
// summary, so an occurrence that starts or ends inside a line is the message losing text instead. Every occurrence is tried (upstream
// _holds_as_block)
func holdsAsBlock(inner, outer string) bool {
	for from := 0; from <= len(outer); {
		at := strings.Index(outer[from:], inner)
		if at < 0 {
			return false
		}
		start := from + at
		before := outer[:start]
		if i := strings.LastIndexByte(before, '\n'); i >= 0 {
			before = before[i+1:]
		}
		after := outer[start+len(inner):]
		if i := strings.IndexByte(after, '\n'); i >= 0 {
			after = after[:i]
		}
		if blankText(before) && blankText(after) {
			return true
		}
		from = start + 1
	}
	return false
}

// imagesReplaced reports whether held is the stored message with its pictures taken out for a note, the way the compressor drops an old
// picture: it keeps fewer pictures, each of them one the stored message has in the same order, and its model text is the stored model
// text with one line of note after it, or the note alone for a stored message without text (upstream _images_replaced)
func imagesReplaced(stored, held *sessionsv1.Message) bool {
	all, kept := stored.GetMedia(), held.GetMedia()
	if len(kept) >= len(all) {
		return false
	}
	at := 0
	for _, picture := range kept {
		for at < len(all) && !proto.Equal(all[at], picture) {
			at++
		}
		if at == len(all) {
			return false
		}
		at++
	}
	note := modelText(held)
	if base := strings.TrimLeftFunc(modelText(stored), unicode.IsSpace); base != "" {
		rest, found := strings.CutPrefix(note, base+"\n")
		if !found {
			return false
		}
		note = rest
	}
	return !blankText(note) && !strings.Contains(note, "\n")
}

// stampPrefix is one time stamp a messaging gateway writes before the text of a user message, such as [Mon 2026-09-28 10:00:00 UTC] or
// [2026-09-28T10:00:00Z], with the white space after it
var stampPrefix = regexp.MustCompile(`^\[(?:[A-Z][a-z]{2} \p{Nd}{4}-\p{Nd}{2}-\p{Nd}{2} \p{Nd}{2}:\p{Nd}{2}:\p{Nd}{2}(?: [A-Za-z0-9_+\-/:]+)?|` +
	`\p{Nd}{4}-\p{Nd}{2}-\p{Nd}{2}T[^\]]+)\]`)

// stripStamps returns the text without the time stamps it starts with, the white space after each included (upstream
// strip_leading_message_timestamps)
func stripStamps(text string) string {
	for {
		found := stampPrefix.FindStringIndex(text)
		if found == nil {
			return text
		}
		text = strings.TrimLeftFunc(text[found[1]:], spaceRune)
	}
}

// heldName is a compacted message as it names a stored message: its place in the list, its identity and its uid
type heldName struct {
	index    int
	identity rowIdentity
	uid      string
}

// indexHeld indexes the compacted messages by the stored message each one names: by row id, the first message that names an id winning,
// and by uid for a message with no row id. A message that names neither never stands for a stored message, since equal text is not the
// same message (upstream _index_held_dicts)
func indexHeld(list []*sessionsv1.Message) (map[int64]heldName, map[string][]heldName) {
	byRow, byUID := map[int64]heldName{}, map[string][]heldName{}
	for i, m := range list {
		if m == nil {
			continue
		}
		named := heldName{index: i, identity: identify(m), uid: m.GetUid()}
		switch {
		case m.GetId() > 0:
			if _, taken := byRow[m.GetId()]; !taken {
				byRow[m.GetId()] = named
			}
		case named.uid != "":
			byUID[named.uid] = append(byUID[named.uid], named)
		}
	}
	return byRow, byUID
}

// carriedTail returns which of the unseen rows, active rows the summary never read, the compacted messages carry already, each with the
// place of the message that carries it, and of those the rows a rewrite of the compressor carries. Such a row is not copied behind the
// compaction, which would store its message twice (upstream _carried_tail_ids). Only a message that names the row, by its id or else by
// its uid, carries it: first a message that replays the row as stored (claimStoredCopy), then, for a row whose uid no other unseen row
// and no active row outside them has, a message whose difference the compressor's own rewrite of the row explains (rewrittenCarry). A
// message carries one row at most and a row is carried once. A row carried by a rewrite is folded as history, never taken out of the view
// the user sees
func carriedTail(ctx context.Context, q querier, session string, unseen []int64, list []*sessionsv1.Message) (map[int64]int, map[int64]bool, error) {
	claims, rewritten := map[int64]int{}, map[int64]bool{}
	if len(unseen) == 0 || len(list) == 0 {
		return claims, rewritten, nil
	}
	byRow, byUID := indexHeld(list)
	listed, err := json.Marshal(unseen)
	if err != nil {
		return nil, nil, err
	}
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND id IN (SELECT value FROM json_each(?)) ORDER BY id`,
		session, string(listed))
	if err != nil {
		return nil, nil, err
	}
	taken := map[int]bool{}
	for _, row := range rows {
		if index := claimStoredCopy(row, list, byRow, byUID, taken); index >= 0 {
			claims[row.GetId()], taken[index] = index, true
		}
	}
	named := map[string]bool{}
	for uid := range byUID {
		named[uid] = true
	}
	for _, held := range byRow {
		if held.uid != "" {
			named[held.uid] = true
		}
	}
	elsewhere, err := uidsActiveOutside(ctx, q, session, rows, unseen, named)
	if err != nil {
		return nil, nil, err
	}
	counts := map[string]int{}
	for _, row := range rows {
		if row.GetUid() != "" {
			counts[row.GetUid()]++
		}
	}
	for _, row := range rows {
		uid := row.GetUid()
		if _, done := claims[row.GetId()]; done || uid == "" || counts[uid] != 1 || elsewhere[uid] {
			continue
		}
		if index := rewrittenCarry(row, list, byRow, byUID, taken); index >= 0 {
			claims[row.GetId()], rewritten[row.GetId()], taken[index] = index, true, true
		}
	}
	return claims, rewritten, nil
}

// claimStoredCopy returns the place of the first message not taken yet that names the row, by its id or its uid, with the row's identity,
// and replays the row as stored, or -1 for none (upstream _claim_stored_copy)
func claimStoredCopy(row *sessionsv1.Message, list []*sessionsv1.Message, byRow map[int64]heldName, byUID map[string][]heldName,
	taken map[int]bool) int {
	identity := identify(row)
	var candidates []int
	if named, found := byRow[row.GetId()]; found && named.identity == identity {
		candidates = append(candidates, named.index)
	}
	if uid := row.GetUid(); uid != "" {
		for _, held := range byUID[uid] {
			if held.identity == identity {
				candidates = append(candidates, held.index)
			}
		}
	}
	for _, index := range candidates {
		if !taken[index] && replaysAs(row, list[index], true) {
			return index
		}
	}
	return -1
}

// rewrittenCarry returns the place of the one message not taken yet that names the row, by its id when it has the row's uid, else by the
// uid alone, when the compressor's rewrite of the row explains how it differs, or -1 for none, which copies the row behind the compaction
// (upstream _rewritten_carry)
func rewrittenCarry(row *sessionsv1.Message, list []*sessionsv1.Message, byRow map[int64]heldName, byUID map[string][]heldName,
	taken map[int]bool) int {
	var candidates []int
	if named, found := byRow[row.GetId()]; found && named.uid == row.GetUid() {
		candidates = []int{named.index}
	} else {
		for _, held := range byUID[row.GetUid()] {
			candidates = append(candidates, held.index)
		}
	}
	candidates = slices.DeleteFunc(candidates, func(index int) bool { return taken[index] })
	if len(candidates) != 1 || !rewriteExplains(row, list[candidates[0]]) {
		return -1
	}
	return candidates[0]
}

// replaysAs reports whether the held message gives the model what the next request would read from the stored row (upstream _replays_as).
// The reasoning and every record of the provider it carries must be the row's, since a different one belongs to an older version of the
// row. With sameContent its model text must be the row's as well. Without it the held message is a rewrite of the compressor, whose text
// takes the place of the row's by design, and the record it dropped with the rewrite is no difference
func replaysAs(row, held *sessionsv1.Message, sameContent bool) bool {
	if reasoning := held.GetReasoning(); reasoning != "" && reasoning != row.GetReasoning() {
		return false
	}
	for key, value := range held.GetCarriers() {
		if stored, found := row.GetCarriers()[key]; len(value) > 0 && (!found || !bytes.Equal(value, stored)) {
			return false
		}
	}
	return !sameContent || modelText(held) == modelText(row)
}

// copyOfCurrentRow reports whether the held message was copied from the row as it is stored now: it carries the version of the row. Text a
// copy holds beyond the row's is then the compressor's, while a copy with another version, or with none, may predate an edit of the row
// that shortened it (upstream _copy_of_current_row)
func copyOfCurrentRow(row, held *sessionsv1.Message) bool {
	return held.GetVersion() != "" && held.GetVersion() == row.GetVersion()
}

// rewriteExplains reports whether the held message differs from the stored row only the way the compressor rewrites a message it keeps:
// the same role, call id and tool calls, the reasoning and records of the row, and either the row's pictures taken out for a note, or, for a
// copy of the row as it is stored now, the row's model text kept whole as lines inside a longer text, such as a summary merged in with a
// header and markers around it (upstream _rewrite_explains). The summary flag alone explains nothing: a copy taken before an edit of the
// row would put the older text back
func rewriteExplains(row, held *sessionsv1.Message) bool {
	if held.GetRole() != row.GetRole() || held.GetToolCallId() != row.GetToolCallId() || callsKey(held.GetToolCalls()) != callsKey(row.GetToolCalls()) {
		return false
	}
	stored, content := modelText(row), modelText(held)
	if !replaysAs(row, held, stored == content) {
		return false
	}
	if imagesReplaced(row, held) {
		return true
	}
	if !copyOfCurrentRow(row, held) {
		return false
	}
	return !blankText(stored) && holdsAsBlock(stored, content)
}

// uidsActiveOutside returns the uids of the unseen rows that a held message names and that an active row outside the unseen rows has too.
// The held message's own row is then that other row, so the unseen row is another version of the message (upstream _uids_active_outside)
func uidsActiveOutside(ctx context.Context, q querier, session string, rows []*sessionsv1.Message, unseen []int64,
	named map[string]bool) (map[string]bool, error) {
	var wanted []string
	for _, row := range rows {
		if uid := row.GetUid(); named[uid] && !slices.Contains(wanted, uid) {
			wanted = append(wanted, uid)
		}
	}
	out := map[string]bool{}
	if len(wanted) == 0 {
		return out, nil
	}
	listed, err := json.Marshal(wanted)
	if err != nil {
		return nil, err
	}
	found, err := q.QueryContext(ctx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND active = 1
		AND message_uid IN (SELECT value FROM json_each(?))`, session, string(listed))
	if err != nil {
		return nil, err
	}
	defer found.Close()
	for found.Next() {
		var id int64
		var uid string
		if err := found.Scan(&id, &uid); err != nil {
			return nil, err
		}
		if !slices.Contains(unseen, id) {
			out[uid] = true
		}
	}
	return out, found.Err()
}

// carriedTailSlots counts the claims whose carrying message is one of the last tail compacted messages, the tail the summary kept: the
// originals of those messages are unseen rows, so the tail that stands for rows the summary read is that much shorter (upstream
// _carried_tail_slots)
func carriedTailSlots(claims map[int64]int, count, tail int) int {
	if tail <= 0 {
		return 0
	}
	n := 0
	for _, index := range claims {
		if index >= count-tail {
			n++
		}
	}
	return n
}

// timeGrain is how far apart in seconds two readings of one stored time may be: the store keeps a time as float seconds, which hold about a
// quarter of a microsecond at present dates, so a time read back and converted can differ in its last digits
const timeGrain = 1e-6

// trustedTime reports whether a time in seconds is one a match by time trusts: from 0 to 4.2e9 seconds, which leaves out a damaged value
// and NaN (upstream coerce_epoch)
func trustedTime(at float64) bool {
	return at >= 0 && at <= 4.2e9
}

// resolveCarried returns the active stored rows of the messages the compacted messages carry over unchanged where those are not the tail at
// their end, such as the head and the tail around the marker of a micro compaction, each once and in order (upstream
// _resolve_carried_row_ids). A message names its row by its id while the row still has its identity, else by the one active row that has
// its identity at its time. A message with no time, or whose identity and time more than one row has, names nothing, and its row stays
// folded history rather than risk taking a message out of view that nothing carries. When every message has an id only those rows are
// read, and every active row when one of the ids no longer names its row
func resolveCarried(ctx context.Context, q querier, session string, carried []*sessionsv1.Message) ([]int64, error) {
	type wanted struct {
		identity rowIdentity
		id       int64
		at       float64
		timed    bool
	}
	var wants []wanted
	var ids []int64
	for _, m := range carried {
		if m == nil {
			continue
		}
		w := wanted{identity: identify(m)}
		if m.GetId() > 0 {
			w.id = m.GetId()
			ids = append(ids, w.id)
		}
		if t := m.GetTime(); t != nil && t.IsValid() {
			if at := seconds(t.AsTime()); trustedTime(at) {
				w.at, w.timed = at, true
			}
		}
		wants = append(wants, w)
	}
	if len(wants) == 0 {
		return nil, nil
	}
	type timedRow struct {
		id       int64
		identity rowIdentity
		at       float64
	}
	index := func(narrow []int64) (map[int64]rowIdentity, []timedRow, error) {
		statement, args := `SELECT id, role, COALESCE(content, ''), COALESCE(tool_call_id, ''), COALESCE(tool_calls, ''), payload,
			CASE WHEN typeof(timestamp) IN ('integer', 'real') THEN timestamp END FROM messages WHERE session_id = ? AND active = 1`, []any{session}
		if narrow != nil {
			listed, err := json.Marshal(narrow)
			if err != nil {
				return nil, nil, err
			}
			statement, args = statement+` AND id IN (SELECT value FROM json_each(?))`, append(args, string(listed))
		}
		rows, err := q.QueryContext(ctx, statement+` ORDER BY id`, args...)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		byID := map[int64]rowIdentity{}
		var timed []timedRow
		for rows.Next() {
			var id int64
			var roleText, text, callID, calls string
			var payload []byte
			var at sql.NullFloat64
			if err := rows.Scan(&id, &roleText, &text, &callID, &calls, &payload, &at); err != nil {
				return nil, nil, err
			}
			media, err := payloadPictures(payload)
			if err != nil {
				return nil, nil, err
			}
			identity := identify(&sessionsv1.Message{Role: role(roleText), Text: text, Media: media, ToolCallId: callID, ToolCalls: decodeCalls(calls)})
			byID[id] = identity
			if at.Valid && trustedTime(at.Float64) {
				timed = append(timed, timedRow{id: id, identity: identity, at: at.Float64})
			}
		}
		return byID, timed, rows.Err()
	}
	every := len(ids) == len(wants)
	var narrow []int64
	if every {
		narrow = ids
	}
	byID, timed, err := index(narrow)
	if err != nil {
		return nil, err
	}
	if every && slices.ContainsFunc(wants, func(w wanted) bool {
		stored, found := byID[w.id]
		return !found || stored != w.identity
	}) {
		if byID, timed, err = index(nil); err != nil {
			return nil, err
		}
	}
	var out []int64
	for _, w := range wants {
		if stored, found := byID[w.id]; w.id > 0 && found && stored == w.identity {
			out = append(out, w.id)
			continue
		}
		if !w.timed {
			continue
		}
		var match int64
		matches := 0
		for _, row := range timed {
			if row.identity == w.identity && math.Abs(row.at-w.at) <= timeGrain {
				match, matches = row.id, matches+1
			}
		}
		if matches == 1 {
			out = append(out, match)
		}
	}
	return distinctIDs(out), nil
}

// distinctIDs returns the ids each once, in the order they first come
func distinctIDs(ids []int64) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// payloadPictures returns the pictures and videos that the payload column of a row holds, none for an empty payload
func payloadPictures(payload []byte) ([]*sessionsv1.Media, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	var extra sessionsv1.Message
	if err := proto.Unmarshal(payload, &extra); err != nil {
		return nil, err
	}
	return extra.GetMedia(), nil
}

// payloadMedia reports whether the payload column of a row holds pictures or videos, which make its content more than its text
func payloadMedia(payload []byte) (bool, error) {
	media, err := payloadPictures(payload)
	return len(media) > 0, err
}

// activeMatches returns the active rows of the session with the role and the text of the held message, in id order: empty for a message
// that was never stored, and for a message, or a row, with pictures, whose text alone does not name it (upstream _matching_active_ids)
func activeMatches(ctx context.Context, q querier, session string, m *sessionsv1.Message) ([]int64, error) {
	if len(m.GetMedia()) > 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT id, payload FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND content = ? ORDER BY id`,
		session, roles[m.GetRole()], storedText(m.GetText()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		var payload []byte
		if err := rows.Scan(&id, &payload); err != nil {
			return nil, err
		}
		media, err := payloadMedia(payload)
		if err != nil {
			return nil, err
		}
		if !media {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// retiredMatches returns the active rows of the session, at or below the watermark, that match the record of a stored message the repair
// of alternating messages merged or dropped without its id: the same role, the record's text as the row's text or as its model text, an
// empty text matching an empty one, the same call id it answers and the ids of its tool calls in order (upstream _matching_retired_ids).
// Rows past the watermark are left out: the repair ran on a history read before the watermark, so an equal row after it is another
// writer's
func retiredMatches(ctx context.Context, q querier, session string, r *sessionsv1.Retired, watermark int64) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, COALESCE(content, ''), COALESCE(api_content, ''), COALESCE(tool_call_id, ''), COALESCE(tool_calls, '')
		FROM messages WHERE session_id = ? AND active = 1 AND role = ? AND id <= ? ORDER BY id`, session, roles[r.GetRole()], watermark)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	want := storedText(r.GetText())
	var out []int64
	for rows.Next() {
		var id int64
		var text, sent, callID, calls string
		if err := rows.Scan(&id, &text, &sent, &callID, &calls); err != nil {
			return nil, err
		}
		if want != storedText(text) && want != storedText(cmp.Or(sent, text)) || callID != r.GetCallId() {
			continue
		}
		var ids []string
		for _, call := range decodeCalls(calls) {
			ids = append(ids, call.GetId())
		}
		if slices.Equal(ids, r.GetCallIds()) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// joinRun returns a run of merged user texts with the next text after it, the two apart by a blank line, and an empty text adding nothing
func joinRun(merged, part string) string {
	switch {
	case merged != "" && part != "":
		return merged + "\n\n" + part
	case merged == "":
		return part
	}
	return merged
}

// mergedRun returns the active stored user messages, at or below the watermark, that the repair of alternating messages merged into the
// held message, in order (upstream _merged_user_run). It returns none, and true, for a message the repair did not mark as merged from two
// or more stored messages, and false when the messages can't be named: a stored message the repair dropped between them matches no single
// row, or more than one run of rows joins to the message's text. The rows the repair dropped are taken out first, so user messages that
// only the drop made neighbours still form the run. A run is that many user rows without pictures in a row whose texts, or whose model
// texts, joined by blank lines are the held text, time stamps a gateway wrote at the start of either left out
func mergedRun(ctx context.Context, q querier, session string, m *sessionsv1.Message, watermark int64) ([]int64, bool, error) {
	width := int(m.GetMerged())
	if m.GetRole() != sessionsv1.Role_ROLE_USER || len(m.GetMedia()) > 0 || width < 2 {
		return nil, true, nil
	}
	dropped := map[int64]bool{}
	for _, r := range m.GetRetired() {
		if r == nil || r.GetOwn() {
			continue
		}
		matches, err := retiredMatches(ctx, q, session, r, watermark)
		if err != nil {
			return nil, false, err
		}
		if len(matches) != 1 {
			return nil, false, nil
		}
		dropped[matches[0]] = true
	}
	rows, err := q.QueryContext(ctx, `SELECT id, role, COALESCE(content, ''), COALESCE(api_content, ''), payload FROM messages
		WHERE session_id = ? AND active = 1 AND id <= ? ORDER BY id`, session, watermark)
	if err != nil {
		return nil, false, err
	}
	type part struct {
		id          int64
		user        bool
		text, model string
	}
	var parts []part
	for rows.Next() {
		var p part
		var roleText, sent string
		var payload []byte
		if err := rows.Scan(&p.id, &roleText, &p.text, &sent, &payload); err != nil {
			rows.Close()
			return nil, false, err
		}
		if dropped[p.id] {
			continue
		}
		if p.user = roleText == roles[sessionsv1.Role_ROLE_USER]; p.user {
			media, err := payloadMedia(payload)
			if err != nil {
				rows.Close()
				return nil, false, err
			}
			p.user = !media
		}
		p.text, p.model = storedText(p.text), storedText(cmp.Or(sent, p.text))
		parts = append(parts, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	content := stripStamps(modelText(m))
	var runs [][]int64
	for start := range parts {
		var byText, byModel string
		for end := start; end < len(parts) && parts[end].user; end++ {
			text, model := parts[end].text, parts[end].model
			if end == start {
				text, model = stripStamps(text), stripStamps(model)
			}
			byText, byModel = joinRun(byText, text), joinRun(byModel, model)
			if !strings.HasPrefix(content, byText) && !strings.HasPrefix(content, byModel) {
				break
			}
			if end-start+1 == width {
				if byText == content || byModel == content {
					run := make([]int64, 0, width)
					for _, p := range parts[start : end+1] {
						run = append(run, p.id)
					}
					runs = append(runs, run)
				}
				break
			}
		}
	}
	switch len(runs) {
	case 0:
		return nil, true, nil
	case 1:
		return runs[0], true, nil
	}
	return nil, false, nil
}

// provedCoverage returns the stored rows a compaction may fold as summarized, and the rows of those that the repair of alternating
// messages merged into another held message, from the ids of the held messages and the held messages without an id (upstream
// _proved_coverage, with the expansion of the records of upstream coverage_for_commit). It reports false, which keeps the watermark, when
// covered is nil or a held stored message can't be named.
//
// Each record of a stored message the repair took out, on a held message without an id, must match one active row, which the proof takes;
// a record of another message's row merged that row away, while the record of the held message's own row, which an assistant merge
// rewrote, stands in its own place. A held message that counts more such messages than it records can't be named. A held message with a
// record of its own row is named by that record alone, since its merged text never was a stored row. Another held message is named by the
// run of stored user messages the repair merged into it, or else by the one active row with its role and text: a message marked as merged
// whose run can't be found, text that more than one row has, and a message from the store that matches no row each give up the proof. A
// message that was never stored names nothing and keeps the proof. Of a run, every row but the first was merged away, apart from the rows
// the message lists among the ids it absorbed, which the tail count of the compaction holds already
func provedCoverage(ctx context.Context, q querier, session string, covered []int64, unresolved []*sessionsv1.Message,
	watermark int64) ([]int64, map[int64]bool, bool, error) {
	if covered == nil {
		return nil, nil, false, nil
	}
	var ids []int64
	for _, id := range covered {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	mergedAway := map[int64]bool{}
	for _, m := range unresolved {
		if m == nil {
			continue
		}
		named, own := 0, false
		for _, r := range m.GetRetired() {
			switch {
			case r == nil:
			case r.GetOwn():
				own = true
			default:
				named++
			}
		}
		if int(m.GetUnnamed()) > named {
			return nil, nil, false, nil
		}
		for _, r := range m.GetRetired() {
			if r == nil {
				continue
			}
			matches, err := retiredMatches(ctx, q, session, r, watermark)
			if err != nil {
				return nil, nil, false, err
			}
			if len(matches) != 1 {
				return nil, nil, false, nil
			}
			ids = append(ids, matches[0])
			if !r.GetOwn() {
				mergedAway[matches[0]] = true
			}
		}
		if own {
			continue
		}
		run, found, err := mergedRun(ctx, q, session, m, watermark)
		if err != nil {
			return nil, nil, false, err
		}
		// Any merge count the repair stamped, one that names no run of two or more included, says the message stands for stored messages
		if !found || m.GetMerged() != 0 && len(run) == 0 {
			return nil, nil, false, nil
		}
		var matches []int64
		if len(run) == 0 {
			if matches, err = activeMatches(ctx, q, session, m); err != nil {
				return nil, nil, false, err
			}
		}
		if len(matches) > 1 || heldPersisted(m) && len(matches) != 1 && len(run) == 0 {
			return nil, nil, false, nil
		}
		if len(matches) > 0 {
			ids = append(ids, matches...)
			continue
		}
		ids = append(ids, run...)
		for _, id := range run[min(1, len(run)):] {
			if !slices.Contains(m.GetAbsorbedIds(), id) {
				mergedAway[id] = true
			}
		}
	}
	return distinctIDs(ids), mergedAway, true, nil
}

// uncountedMerged counts the stored messages the tail messages stand for beyond one each, which the positional fold of the watermark
// path takes on top of the tail count (upstream _uncounted_merged_rows): for a message without a row id, the user messages merged into it
// past the first that it does not list among the ids it absorbed, and the messages it counts that the repair dropped behind it or merged
// into it. A message with a row id is one stored row, written back whole by an earlier compaction
func uncountedMerged(tail []*sessionsv1.Message) int {
	n := 0
	for _, m := range tail {
		if m == nil || m.GetId() > 0 {
			continue
		}
		n += max(0, int(m.GetMerged())-1-len(m.GetAbsorbedIds())) + max(0, int(m.GetUnnamed()))
	}
	return n
}

// tailOriginals returns the newest summarized rows that the tail messages stand for: the last tail of them, widened while the window holds
// rows the repair merged away, since a message that merged rows stands for each of them (upstream _tail_originals)
func tailOriginals(summarized []int64, tail int, mergedAway map[int64]bool) []int64 {
	width := tail
	for {
		window := summarized[max(0, len(summarized)-width):]
		need := tail
		for _, id := range window {
			if mergedAway[id] {
				need++
			}
		}
		if need <= width || width >= len(summarized) {
			return window
		}
		width = need
	}
}
