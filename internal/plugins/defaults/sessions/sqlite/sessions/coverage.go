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

// Compaction coverage proofs (upstream coverage.py) determine which stored messages the compressor retained,
// which concurrent messages are already preserved in the compacted output to avoid duplication, and which messages
// were merged or dropped by role-alternation repair. If coverage cannot be proved, compaction falls back to the watermark.
//
// Retained messages are tracked using either display text (role-alternation repair) or model-facing text (context compressor).

// rowIdentity uniquely identifies a stored message within its session by role, stored text, media, tool call ID, and tool calls.
type rowIdentity struct {
	role   sessionsv1.Role
	text   string
	media  string
	callID string
	calls  string
}

// identify returns the rowIdentity for m.
func identify(m *sessionsv1.Message) rowIdentity {
	return rowIdentity{role: m.GetRole(), text: storedText(m.GetText()), media: mediaKey(m.GetMedia()), callID: m.GetToolCallId(),
		calls: callsKey(m.GetToolCalls())}
}

// mediaKey returns a canonical string encoding MIME types and SHA-256 digests for media, or empty if absent.
func mediaKey(media []*sessionsv1.Media) string {
	var b strings.Builder
	for _, item := range media {
		sum := sha256.Sum256(item.GetData())
		b.WriteString(strconv.Quote(item.GetMimeType()))
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()
}

// storedText normalizes invalid UTF-8 sequences to the replacement character to match SQLite storage.
func storedText(text string) string {
	return strings.ToValidUTF8(text, "�")
}

// modelText returns the normalized model-facing text for m.
func modelText(m *sessionsv1.Message) string {
	return storedText(contexts.Text(m))
}

// callsKey returns a canonical string encoding tool call IDs, names, and arguments in order.
func callsKey(calls []*sessionsv1.ToolCall) string {
	var b strings.Builder
	for _, call := range calls {
		for _, field := range []string{call.GetId(), call.GetName(), call.GetArguments()} {
			b.WriteString(strconv.Quote(storedText(field)))
		}
	}
	return b.String()
}

// heldPersisted reports whether a source message without a row ID originated from the database.
func heldPersisted(m *sessionsv1.Message) bool {
	return m.GetVersion() != ""
}

// spaceRune reports whether r is Unicode whitespace or an ASCII separator (U+001C..U+001F).
func spaceRune(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// blankText reports whether text contains only whitespace runes.
func blankText(text string) bool {
	return strings.TrimFunc(text, spaceRune) == ""
}

// holdsAsBlock reports whether inner appears in outer as complete lines bounded only by whitespace on either side.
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

// imagesReplaced reports whether the candidate matches stored with some or all media replaced by a single-line note.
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

// stampPrefix matches leading gateway timestamp prefixes such as [Mon 2026-09-28 10:00:00 UTC] or [2026-09-28T10:00:00Z].
var stampPrefix = regexp.MustCompile(`^\[(?:[A-Z][a-z]{2} \p{Nd}{4}-\p{Nd}{2}-\p{Nd}{2} \p{Nd}{2}:\p{Nd}{2}:\p{Nd}{2}(?: [A-Za-z0-9_+\-/:]+)?|` +
	`\p{Nd}{4}-\p{Nd}{2}-\p{Nd}{2}T[^\]]+)\]`)

// stripStamps removes leading gateway timestamp prefixes and following whitespace from text.
func stripStamps(text string) string {
	for {
		found := stampPrefix.FindStringIndex(text)
		if found == nil {
			return text
		}
		text = strings.TrimLeftFunc(text[found[1]:], spaceRune)
	}
}

// heldName indexes a compacted message by list index, identity, and UID.
type heldName struct {
	index    int
	identity rowIdentity
	uid      string
}

// indexHeld indexes compacted messages by row ID (first match wins) and by UID for messages without a row ID.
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

// carriedTail identifies unseen active rows already preserved in list, returning row-to-list-index claims and which rows were rewritten.
// Rewritten entries remain folded history rather than being removed from display.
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

// claimStoredCopy returns the index of the first unclaimed message in list matching row by ID or UID and identity, or -1.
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

// rewrittenCarry returns the index of a unique unclaimed message matching row by ID/UID with a valid compressor rewrite difference, or -1.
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

// replaysAs reports whether the candidate preserves row's reasoning, provider carriers, and optionally model text.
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

// copyOfCurrentRow reports whether the candidate matches the current row version, ensuring any extra text came from the compressor rather than an old edit.
func copyOfCurrentRow(row, held *sessionsv1.Message) bool {
	return held.GetVersion() != "" && held.GetVersion() == row.GetVersion()
}

// rewriteExplains reports whether the candidate differs from row only by image replacement or by wrapping the current row's text as complete lines.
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

// uidsActiveOutside returns UIDs present on unseen rows that also appear on active rows outside unseen.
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

// carriedTailSlots counts how many claimed rows sit within the last tail positions of list.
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

// timeGrain is the float-seconds tolerance for round-tripping timestamps through SQLite.
const timeGrain = 1e-6

// trustedTime reports whether at is a valid Unix timestamp in seconds within [0, 4.2e9].
func trustedTime(at float64) bool {
	return at >= 0 && at <= 4.2e9
}

// resolveCarried resolves non-tail preserved messages to their active stored row IDs by row ID or unique identity-and-timestamp match.
// Ambiguous or unidentifiable messages are skipped so unrelated rows are never removed from display.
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

// distinctIDs deduplicates ids while preserving first-seen order.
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

// payloadPictures extracts media attachments from a serialized message payload.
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

// payloadMedia reports whether a serialized payload contains any media attachments.
func payloadMedia(payload []byte) (bool, error) {
	media, err := payloadPictures(payload)
	return len(media) > 0, err
}

// activeMatches returns active row IDs without media matching m's role and stored text, or nil if m has media.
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

// retiredMatches returns active row IDs at or below watermark matching a retired record's role, text or sent text, and tool call IDs.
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

// joinRun concatenates non-empty user message parts with a blank line separator.
func joinRun(merged, part string) string {
	switch {
	case merged != "" && part != "":
		return merged + "\n\n" + part
	case merged == "":
		return part
	}
	return merged
}

// mergedRun finds the unique contiguous run of active user rows (up to watermark, excluding repaired drops) merged into m.
// Returns (nil, true, nil) when m is not marked as merged, and (nil, false, nil) if ambiguity or missing drops prevent identification.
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

// provedCoverage returns the covered row IDs and merged-away subset from covered IDs and unresolved source messages.
// Returns proved=false if covered is nil or any persisted source message cannot be uniquely matched.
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
		// Any non-zero merge count indicates the message represents stored rows, even if no run of >=2 was found.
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

// uncountedMerged counts extra stored rows represented by merged or dropped messages in tail beyond one row per message.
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

// tailOriginals returns the trailing summarized row IDs corresponding to tail, expanding the window for mergedAway rows.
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
