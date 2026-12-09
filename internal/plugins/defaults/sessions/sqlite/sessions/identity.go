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

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// callID returns the provider id that a tool call pairs by: its id trimmed and cut at the first |, because a bridge writes the pairing id and
// the response item id of one call as call|item. It returns the whole trimmed id when nothing comes before the |
func callID(id string) string {
	id = strings.TrimSpace(id)
	if head, _, _ := strings.Cut(id, "|"); strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return id
}

// callSpellings returns every spelling of a tool call id that a result can name the call by: the whole id trimmed, then each part between
// the | marks trimmed, without empty or repeated spellings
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

// stampCalls gives each tool call of the message that has no uid a uid. A call takes the uid of another call in the message with the same
// provider id, so the calls of one reply that repeat an id share one uid and their results all pair with it, and any other call gets a new
// uid. A call keeps a uid it has, so a copy, a branch, an import and a compaction keep the uid of every call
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

// pairCall gives a tool result that has no call uid the uid of the call it answers. The call is the newest one that names any spelling of
// the result's id among the assistant rows the session stored after its last user row, so a result never pairs across a user turn and a
// newer call answers before an older call that a provider gave the same id. Within one row the last such call answers. Rows that the same
// write stored before the result count, so a result pairs with a call that came in the same batch. A result that no stored call answers
// keeps no call uid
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

// answeringCall returns the uid that the calls of one row answer the wanted spellings with, and whether any call names one. Of the calls
// that name one, the last that has a uid answers, so a later call of the row without a uid leaves the uid of an earlier one. A row whose
// calls name one only without a uid answers with an empty uid, so an older row never answers in place of it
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

// restoreRowIdentity gives a message the identity of the stored row that holds it, since the stored identity wins over the message's: the
// row's uid and the uid of the call it answers when the row has them, and for each tool call the uid the row holds for the same call. Calls
// are matched by callID occurrence by occurrence, the nth call of a provider id taking the uid of the nth stored call of that id that has
// one, and a call the row does not hold keeps its own uid, so a later occurrence a fold added is never stripped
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

// encodeCallUIDs returns the text the tool_call_uids column keeps for the calls: a JSON array with the uid of each call in call order and an
// empty string for a call without a uid. It returns an empty text, which insert stores as NULL, when no call has a uid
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

// uidsText returns the JSON array of the uids, each with bytes that are no UTF-8 made the replacement character, so the array read back
// encodes to the same text again
func uidsText(uids []string) (string, error) {
	valid := make([]string, len(uids))
	for i, uid := range uids {
		valid[i] = strings.ToValidUTF8(uid, "�")
	}
	data, err := json.Marshal(valid)
	return string(data), err
}

// withCallUIDs sets the uid of each call from the text of a tool_call_uids column, the uid at the same place as the call, and returns the
// calls. An entry that is no text gives the call at its place no uid, and the other entries keep theirs. A text that is valid JSON but no
// array sets nothing, and a text that is no JSON sets nothing and is logged
func withCallUIDs(calls []*sessionsv1.ToolCall, text string) []*sessionsv1.ToolCall {
	if text == "" || len(calls) == 0 {
		return calls
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		log.Warn().Err(err).Msg("A stored list of tool call uids is not JSON, so its tool calls read without uids")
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

// uniqueUIDs returns the uids that are not empty, each once and in their order, so a merged message stands for each message it absorbed once
func uniqueUIDs(uids []string) []string {
	var out []string
	for _, uid := range uids {
		if uid != "" && !slices.Contains(out, uid) {
			out = append(out, uid)
		}
	}
	return out
}

// absorbedText returns the text the absorbed_message_uids column keeps for the uids: a JSON array of the uids that are not empty, each once
// and in their order, with bytes that are no UTF-8 made the replacement character first. It returns an empty text, which insert stores as
// NULL, when no uid is left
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

// absorbedUIDs returns the uids that the text of an absorbed_message_uids column names: the entries of its JSON array that are text and not
// empty, each once and in their order. A text that is valid JSON but no array names none, and a text that is no JSON names none and is
// logged
func absorbedUIDs(text string) []string {
	if text == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		log.Warn().Err(err).Msg("A stored list of absorbed message uids is not JSON, so the message reads as absorbing none")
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

// ownedColumns holds the values insert writes for the columns that a message owns, encoded the way the row keeps them
type ownedColumns struct {
	content, calls, uids, absorbed string
	payload                        []byte
}

// encodeOwned encodes the columns that the message owns. It stamps no uid, so a caller stamps the calls first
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

// rowVersion returns the version of a stored message: a hash over the columns the message owns, which are its text, tool call id, tool calls
// with their uids, tool name, effect disposition, token count, finish reason, reasoning, failure flag, payload, observed flag, summary flag
// and absorbed uids.
// Its role, time, uids, state, model-only flag and display columns are left out, so a fold, a rewind, a reaction or a new display kind
// leaves the version as it was. A read hashes the stored values and insert the values it stores, which are the encodings encodeOwned
// gives, so the three agree, and a prune that rewrites the row in place refuses when the version it holds no longer matches. A message
// that insert could not store has an empty version
func rowVersion(m *sessionsv1.Message) string {
	o, err := encodeOwned(m)
	if err != nil {
		return ""
	}
	return o.version(m)
}

// version hashes the owned columns in a fixed order, each with a type tag and its length, and returns the first 16 bytes of the hash in hex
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

// hashValue writes one value into the hash: its type tag, its length in eight bytes and its bytes, so no two lists of values hash alike
func hashValue(h hash.Hash, tag byte, data []byte) {
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(data)))
	h.Write([]byte{tag})
	h.Write(size[:])
	h.Write(data)
}
