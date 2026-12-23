package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// callID returns the pairing prefix before the first '|', or the full trimmed id if none is present.
func callID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// callSpellings returns all unique, trimmed ID variants for matching a tool result (full ID plus '|'-delimited parts).
func callSpellings(id string) []string {
	var out []string
	add := func(spelling string) {
		if spelling = strings.TrimSpace(spelling); spelling != "" && !slices.Contains(out, spelling) {
			out = append(out, spelling)
		}
	}
	add(id)
	for part := range strings.SplitSeq(id, "|") {
		add(part)
	}
	return out
}

// stampCalls assigns UIDs to tool calls without one, sharing UIDs across calls in the same message that share a callID.
func stampCalls(m *sessionsv1.Message) {
	byID := map[string]string{}
	for _, call := range m.GetToolCalls() {
		if id := callID(call.GetId()); id != "" && call.GetUid() != "" {
			if _, held := byID[id]; !held {
				byID[id] = call.GetUid()
			}
		}
	}
	for _, call := range m.GetToolCalls() {
		if call == nil || call.GetUid() != "" {
			continue
		}
		id := callID(call.GetId())
		if uid, held := byID[id]; id != "" && held {
			call.Uid = uid
			continue
		}
		call.Uid = strs.Random(16)
		if id != "" {
			byID[id] = call.Uid
		}
	}
}

// pairCall assigns ToolCallUid on a tool result from the newest matching assistant call after the last user message.
func pairCall(ctx context.Context, q querier, session string, m *sessionsv1.Message) error {
	wanted := callSpellings(m.GetToolCallId())
	if m.GetRole() != sessionsv1.Role_ROLE_TOOL || m.GetToolCallUid() != "" || len(wanted) == 0 {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT tool_calls, COALESCE(tool_call_uids, '') FROM messages WHERE session_id = ?1 AND role = 'assistant'
		AND tool_calls IS NOT NULL AND id > COALESCE((SELECT id FROM messages WHERE session_id = ?1 AND role = 'user' ORDER BY id DESC LIMIT 1), 0)
		ORDER BY id DESC`, session)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var calls, uids string
		if err := rows.Scan(&calls, &uids); err != nil {
			return err
		}
		if uid, named := answeringCall(withCallUIDs(decodeCalls(calls), uids), wanted); named {
			m.ToolCallUid = uid
			return nil
		}
	}
	return rows.Err()
}

// answeringCall returns the UID of the last matching tool call in calls and whether any call matched wanted.
func answeringCall(calls []*sessionsv1.ToolCall, wanted []string) (string, bool) {
	uid, named := "", false
	for _, call := range calls {
		if slices.ContainsFunc(callSpellings(call.GetId()), func(spelling string) bool { return slices.Contains(wanted, spelling) }) {
			named = true
			if call.GetUid() != "" {
				uid = call.GetUid()
			}
		}
	}
	return uid, named
}

// restoreRowIdentity copies stored message and per-occurrence tool-call UIDs from row onto m while keeping extra folded calls.
func restoreRowIdentity(m, row *sessionsv1.Message) {
	if uid := row.GetUid(); uid != "" {
		m.Uid = uid
	}
	if uid := row.GetToolCallUid(); uid != "" {
		m.ToolCallUid = uid
	}
	byID, seen := map[string][]string{}, map[string]int{}
	for _, call := range row.GetToolCalls() {
		if id := callID(call.GetId()); id != "" {
			byID[id] = append(byID[id], call.GetUid())
		}
	}
	for _, call := range m.GetToolCalls() {
		id := callID(call.GetId())
		if call == nil || id == "" {
			continue
		}
		if n := seen[id]; n < len(byID[id]) && byID[id][n] != "" {
			call.Uid = byID[id][n]
		}
		seen[id]++
	}
}

// encodeCallUIDs serializes tool call UIDs as a JSON string array, returning "" if no call has a UID.
func encodeCallUIDs(calls []*sessionsv1.ToolCall) (string, error) {
	uids := make([]string, len(calls))
	held := false
	for i, call := range calls {
		uids[i] = call.GetUid()
		held = held || uids[i] != ""
	}
	if !held {
		return "", nil
	}
	return uidsText(uids)
}

// uidsText marshals uids as a JSON array after normalizing invalid UTF-8 bytes to replacement characters.
func uidsText(uids []string) (string, error) {
	valid := make([]string, len(uids))
	for i, uid := range uids {
		valid[i] = strings.ToValidUTF8(uid, "�")
	}
	data, err := json.Marshal(valid)
	return string(data), err
}

// withCallUIDs applies tool call UIDs from a stored JSON array to calls, logging and ignoring invalid JSON.
func withCallUIDs(calls []*sessionsv1.ToolCall, text string) []*sessionsv1.ToolCall {
	if text == "" || len(calls) == 0 {
		return calls
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		log.Warn().Err(err).Msg("Invalid JSON in stored tool_call_uids; reading tool calls without UIDs")
		return calls
	}
	items, _ := value.([]any)
	for i, call := range calls {
		if i < len(items) && call != nil {
			call.Uid, _ = items[i].(string)
		}
	}
	return calls
}

// uniqueUIDs returns non-empty UIDs deduplicated in original order.
func uniqueUIDs(uids []string) []string {
	var out []string
	for _, uid := range uids {
		if uid != "" && !slices.Contains(out, uid) {
			out = append(out, uid)
		}
	}
	return out
}

// absorbedText encodes unique non-empty absorbed UIDs as a JSON array, returning "" if none remain.
func absorbedText(uids []string) (string, error) {
	valid := make([]string, len(uids))
	for i, uid := range uids {
		valid[i] = strings.ToValidUTF8(uid, "�")
	}
	kept := uniqueUIDs(valid)
	if len(kept) == 0 {
		return "", nil
	}
	return uidsText(kept)
}

// absorbedUIDs parses a JSON array of absorbed message UIDs, logging and returning nil on invalid JSON.
func absorbedUIDs(text string) []string {
	if text == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		log.Warn().Err(err).Msg("Invalid JSON in stored absorbed_message_uids; reading as empty")
		return nil
	}
	items, _ := value.([]any)
	uids := make([]string, 0, len(items))
	for _, item := range items {
		if uid, ok := item.(string); ok {
			uids = append(uids, uid)
		}
	}
	return uniqueUIDs(uids)
}

// ownedColumns stores the serialized column values included in a message's content version hash.
type ownedColumns struct {
	content, calls, uids, absorbed string
	payload                        []byte
}

// encodeOwned encodes the owned columns of m without minting UIDs.
func encodeOwned(m *sessionsv1.Message) (ownedColumns, error) {
	o := ownedColumns{content: strings.ToValidUTF8(m.GetText(), "�")}
	var err error
	if o.calls, err = encodeCalls(m.GetToolCalls()); err != nil {
		return o, err
	}
	if o.uids, err = encodeCallUIDs(m.GetToolCalls()); err != nil {
		return o, err
	}
	if o.absorbed, err = absorbedText(m.GetAbsorbed()); err != nil {
		return o, err
	}
	o.payload, err = payloadOf(m)
	return o, err
}

// rowVersion hashes the content-owned columns of m so in-place prunes detect concurrent edits while ignoring state/display columns.
func rowVersion(m *sessionsv1.Message) string {
	o, err := encodeOwned(m)
	if err != nil {
		return ""
	}
	return o.version(m)
}

// version hashes owned columns with length-prefixed type tags and returns the first 16 bytes in hex.
func (o ownedColumns) version(m *sessionsv1.Message) string {
	h := sha256.New()
	text := func(value string) { hashValue(h, 'S', []byte(value)) }
	number := func(value int64) { hashValue(h, 'I', strconv.AppendInt(nil, value, 10)) }
	text(o.content)
	text(m.GetToolCallId())
	text(o.calls)
	text(m.GetToolName())
	text(m.GetEffectDisposition())
	number(m.GetTokens())
	text(m.GetFinishReason())
	text(m.GetReasoning())
	number(int64(boolInt(m.GetFailed())))
	hashValue(h, 'B', o.payload)
	number(int64(boolInt(m.GetObserved())))
	number(int64(boolInt(m.GetSummary())))
	text(o.absorbed)
	text(o.uids)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// hashValue writes a type tag, 8-byte big-endian length, and payload bytes into h.
func hashValue(h hash.Hash, tag byte, data []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	h.Write([]byte{tag})
	h.Write(size[:])
	h.Write(data)
}
