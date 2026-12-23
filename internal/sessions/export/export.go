// Package export serializes sessions as JSONL backups, verified Markdown/QMD transcripts,
// standalone HTML pages, user prompt logs, and Claude Code JSONL traces.
package export

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var roleNames = sync.OnceValue(func() map[sessionsv1.Role]string {
	return map[sessionsv1.Role]string{
		sessionsv1.Role_ROLE_USER:      "user",
		sessionsv1.Role_ROLE_ASSISTANT: "assistant",
		sessionsv1.Role_ROLE_TOOL:      "tool",
		sessionsv1.Role_ROLE_SYSTEM:    "system",
	}
})

// Role returns the export role name for m.
func Role(m *sessionsv1.Message) string {
	if name, ok := roleNames()[m.GetRole()]; ok {
		return name
	}
	return "unknown"
}

// iso formats t as UTC ISO-8601 with microseconds.
func iso(t *timestamppb.Timestamp) any {
	if t == nil {
		return nil
	}
	return t.AsTime().UTC().Format("2006-01-02T15:04:05.000000Z")
}

func seconds(t *timestamppb.Timestamp) any {
	if t == nil {
		return nil
	}
	// Represent timestamps outside int64 nanosecond bounds using whole seconds to avoid overflow into the import trust window.
	if s := t.GetSeconds(); s <= math.MinInt64/1_000_000_000 || s >= math.MaxInt64/1_000_000_000 {
		return float64(s) + float64(t.GetNanos())/1e9
	}
	return float64(t.AsTime().UnixNano()) / 1e9
}

// finite returns nil for NaN or Inf so unrepresentable floats do not fail JSON encoding.
func finite(value float64) any {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return value
}

// billedCost returns the billed cost or nil if no API call reported a billed amount.
func billedCost(usage *sessionsv1.Usage) any {
	if !usage.GetBilled() && usage.GetActualCost() == 0 {
		return nil
	}
	return finite(usage.GetActualCost())
}

// projectOf returns the project ID, "" if explicitly detached, or nil if inferred from directory.
func projectOf(s *sessionsv1.Session) any {
	if s.GetProjectDetached() && s.GetProjectId() == "" {
		return ""
	}
	return strs.Nullable(s.GetProjectId())
}

// Kept returns non-removed messages from a stored transcript.
func Kept(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return slices.DeleteFunc(slices.Clone(messages), func(m *sessionsv1.Message) bool { return m.GetRemoved() })
}

// Redact returns cloned transcripts with secrets masked across all string fields,
// including titles, prompts, tools, attachments, and JSON payloads in carriers and stored rows.
func Redact(transcripts []*sessionsv1.Transcript) []*sessionsv1.Transcript {
	mask := func(text string) string { return redact.File(text, true) }
	out := make([]*sessionsv1.Transcript, len(transcripts))
	for i, t := range transcripts {
		copied := proto.Clone(t).(*sessionsv1.Transcript)
		// Mask stored row values individually so redaction preserves valid JSON.
		row := copied.GetRow()
		copied.Row = ""
		masked(copied.ProtoReflect(), mask)
		copied.Row = maskedRow(row, mask)
		out[i] = copied
	}
	return out
}

// masked recursively redacts all string fields and JSON byte payloads in m, preserving non-JSON bytes.
func masked(m protoreflect.Message, mask func(string) string) {
	m.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case field.IsMap():
			entries, kind := m.Mutable(field).Map(), field.MapValue().Kind()
			entries.Range(func(key protoreflect.MapKey, item protoreflect.Value) bool {
				switch kind {
				case protoreflect.StringKind:
					entries.Set(key, protoreflect.ValueOfString(mask(item.String())))
				case protoreflect.BytesKind:
					entries.Set(key, protoreflect.ValueOfBytes(maskedJSON(item.Bytes(), mask)))
				case protoreflect.MessageKind:
					masked(entries.Mutable(key).Message(), mask)
				}
				return true
			})
		case field.IsList():
			list := m.Mutable(field).List()
			for i := range list.Len() {
				switch field.Kind() {
				case protoreflect.StringKind:
					list.Set(i, protoreflect.ValueOfString(mask(list.Get(i).String())))
				case protoreflect.MessageKind:
					masked(list.Get(i).Message(), mask)
				}
			}
		case field.Kind() == protoreflect.StringKind:
			m.Set(field, protoreflect.ValueOfString(mask(value.String())))
		case field.Kind() == protoreflect.MessageKind:
			masked(m.Mutable(field).Message(), mask)
		}
		return true
	})
}

// maskedJSON redacts string values inside JSON data while leaving keys, numbers, and non-JSON bytes unchanged.
func maskedJSON(data []byte, mask func(string) string) []byte {
	decoded, err := jsonx.Decode(data)
	if err != nil {
		return data
	}
	out, err := json.Marshal(maskedValue(decoded, mask))
	if err != nil {
		return data
	}
	return out
}

// maskedRow redacts string values inside a JSON object row, returning "" if row is not a JSON object.
func maskedRow(row string, mask func(string) string) string {
	decoded, err := jsonx.Decode([]byte(row))
	if _, ok := decoded.(*jsonx.Object); err != nil || !ok {
		return ""
	}
	out, err := json.Marshal(maskedValue(decoded, mask))
	if err != nil {
		return ""
	}
	return string(out)
}

// maskedValue recursively redacts strings in decoded JSON lists and objects.
func maskedValue(value any, mask func(string) string) any {
	switch v := value.(type) {
	case string:
		return mask(v)
	case []any:
		for i, item := range v {
			v[i] = maskedValue(item, mask)
		}
	case *jsonx.Object:
		for _, key := range v.Keys() {
			v.Set(key, maskedValue(v.Value(key), mask))
		}
	}
	return value
}

// record builds the JSONL backup map for a transcript.
func record(t *sessionsv1.Transcript) map[string]any {
	s := t.GetSession()
	usage, peer := s.GetUsage(), s.GetPeer()
	out := map[string]any{
		"id": s.GetId(), "profile_name": s.GetProfile(), "source": s.GetSource(), "surface": strs.Nullable(s.GetSurface()),
		"relation": strs.Nullable(s.GetRelation()), "conversation_id": strs.Nullable(s.GetConversationId()), "account": strs.Nullable(s.GetAccount()),
		"effort": strs.Nullable(s.GetEffort()), "speed": strs.Nullable(s.GetSpeed()), "route_from": strs.Nullable(s.GetRouteFrom()),
		"subagent_id": strs.Nullable(s.GetSubagentId()), "transcript_path": strs.Nullable(s.GetTranscriptPath()),
		"user_id": strs.Nullable(peer.GetUserId()), "session_key": strs.Nullable(peer.GetSessionKey()), "chat_id": strs.Nullable(peer.GetChatId()),
		"chat_type": strs.Nullable(peer.GetChatType()), "thread_id": strs.Nullable(peer.GetThreadId()), "display_name": strs.Nullable(peer.GetDisplayName()),
		"origin_json": strs.Nullable(peer.GetOrigin()), "model": strs.Nullable(s.GetModel()), "model_config": strs.Nullable(s.GetModelConfig()),
		"system_prompt": strs.Nullable(t.GetSystemPrompt()), "parent_session_id": strs.Nullable(s.GetParentId()), "started_at": seconds(s.GetCreated()),
		"ended_at": seconds(s.GetEnded()), "end_reason": strs.Nullable(s.GetEndReason()), "message_count": s.GetMessages(), "tool_call_count": s.GetToolCalls(),
		"input_tokens": usage.GetInput(), "output_tokens": usage.GetOutput(), "cache_read_tokens": usage.GetCacheRead(),
		"cache_write_tokens": usage.GetCacheWrite(), "reasoning_tokens": usage.GetReasoning(), "api_call_count": usage.GetApiCalls(),
		"cwd": strs.Nullable(s.GetDirectory()), "git_branch": strs.Nullable(s.GetGitBranch()), "git_repo_root": strs.Nullable(s.GetGitRoot()),
		"billing_provider": strs.Nullable(s.GetProvider()), "billing_base_url": strs.Nullable(s.GetBaseUrl()), "billing_mode": strs.Nullable(s.GetBillingMode()),
		"estimated_cost_usd": finite(usage.GetEstimatedCost()), "actual_cost_usd": billedCost(usage),
		"cost_status": strs.Nullable(usage.GetCostStatus()), "cost_source": strs.Nullable(usage.GetCostSource()),
		"pricing_version": strs.Nullable(usage.GetPricingVersion()), "title": strs.Nullable(s.GetTitle()), "title_source": strs.Nullable(s.GetTitleSource()),
		"last_activity_at": seconds(s.GetUpdated()), "last_activity_description": strs.Nullable(s.GetActivity()),
		"last_activity_provenance": strs.Nullable(s.GetLastActivityProvenance()), "rewind_count": s.GetRewinds(),
		"archived": s.GetArchived(), "auto_archived": s.GetAutoArchived(), "pinned": s.GetPinned(), "hidden": s.GetHidden(),
		// Session-specific approval mode alongside the boolean flag used by the upstream format for off mode.
		"approval_mode": strs.Nullable(s.GetApprovalMode()), "yolo": s.GetApprovalMode() == approvalsconfig.Off,
		"last_read_at": seconds(s.GetRead()), "last_active": seconds(s.GetUpdated()), "project_id": projectOf(s),
		"transport_profile": strs.Nullable(s.GetTransportProfile()), "fork_after_row_id": s.GetForkAfterRowId(),
	}
	// Offered tool names used by trajectory exports and prompt repair.
	if len(t.GetTools()) > 0 {
		out["tool_names"] = t.GetTools()
	}
	// Compaction lineage session IDs, oldest first.
	if len(t.GetSegments()) > 0 {
		out["lineage_session_ids"] = t.GetSegments()
	}
	// Merge extra columns from the stored row without overwriting derived fields or tool_names.
	if stored, err := jsonx.Decode([]byte(t.GetRow())); err == nil {
		if row, ok := stored.(*jsonx.Object); ok {
			for _, key := range row.Keys() {
				if _, taken := out[key]; !taken && key != "tool_names" {
					out[key] = row.Value(key)
				}
			}
		}
	}
	messages := make([]map[string]any, len(t.GetMessages()))
	for i, m := range t.GetMessages() {
		messages[i] = message(s.GetId(), m)
	}
	out["messages"] = messages
	out["timings"] = timings(t.GetMessages())
	return out
}

func message(session string, m *sessionsv1.Message) map[string]any {
	// Align tool_call_uids entries with their corresponding tool_calls.
	var calls, uids any
	if len(m.GetToolCalls()) > 0 {
		list := make([]map[string]any, len(m.GetToolCalls()))
		held := make([]string, len(m.GetToolCalls()))
		for i, call := range m.GetToolCalls() {
			list[i] = map[string]any{"id": call.GetId(), "type": "function", "function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}}
			held[i] = call.GetUid()
		}
		calls, uids = list, held
	}
	out := map[string]any{
		"id": m.GetId(), "session_id": session, "role": Role(m), "content": m.GetText(), "tool_call_id": strs.Nullable(m.GetToolCallId()), "tool_calls": calls,
		"tool_name": strs.Nullable(m.GetToolName()), "timestamp": seconds(m.GetTime()), "token_count": m.GetTokens(), "finish_reason": strs.Nullable(m.GetFinishReason()),
		"reasoning": strs.Nullable(m.GetReasoning()), "platform_message_id": strs.Nullable(m.GetPlatformId()), "active": !m.GetCompacted() && !m.GetRemoved(), "compacted": m.GetCompacted(),
		"api_content": strs.Nullable(m.GetSent()), "display_kind": strs.Nullable(m.GetDisplay()), "message_uid": m.GetUid(), "absorbed_message_uids": m.GetAbsorbed(),
		"failed": m.GetFailed(), "model_only": m.GetModelOnly(), "tool_call_uids": uids, "tool_call_uid": strs.Nullable(m.GetToolCallUid()),
		"observed": m.GetObserved(), "once_key": strs.Nullable(m.GetOnce()), "admission": strs.Nullable(m.GetAdmission()), "display_metadata": metadata(m),
		"effect_disposition": strs.Nullable(m.GetEffectDisposition()),
	}
	if m.GetSummary() {
		out["_compressed_summary"] = true
	}
	if len(m.GetCarriers()) > 0 {
		out["carriers"] = m.GetCarriers()
	}
	if len(m.GetMedia()) > 0 {
		media := make([]map[string]any, len(m.GetMedia()))
		for i, item := range m.GetMedia() {
			media[i] = map[string]any{"mime_type": item.GetMimeType(), "data": item.GetData()}
		}
		out["media"] = media
	}
	if len(m.GetAttachments()) > 0 {
		attached := make([]map[string]any, len(m.GetAttachments()))
		for i, item := range m.GetAttachments() {
			attached[i] = map[string]any{"reference": item.GetReference(), "tokens": item.GetTokens(), "failure": strs.Nullable(item.GetFailure())}
		}
		out["attachments"] = attached
	}
	if m.GetShown() != "" {
		out["shown"] = m.GetShown()
	}
	if spent := m.GetSpent(); spent != nil {
		out["spent"] = map[string]any{"input_tokens": spent.GetInput(), "output_tokens": spent.GetOutput(),
			"cache_read_tokens": spent.GetCacheRead(), "cache_write_tokens": spent.GetCacheWrite(), "reasoning_tokens": spent.GetReasoning(),
			"api_call_count": spent.GetApiCalls(), "estimated_cost_usd": finite(spent.GetEstimatedCost()), "actual_cost_usd": billedCost(spent),
			"cost_status": strs.Nullable(spent.GetCostStatus()), "cost_source": strs.Nullable(spent.GetCostSource()),
			"pricing_version": strs.Nullable(spent.GetPricingVersion()), "tier": strs.Nullable(spent.GetTier())}
	}
	if len(m.GetInjections()) > 0 {
		found := make([]map[string]any, len(m.GetInjections()))
		for i, injection := range m.GetInjections() {
			found[i] = map[string]any{"from": injection.GetFrom(), "threats": injection.GetThreats(), "did": injection.GetDid()}
		}
		out["injections"] = found
	}
	return out
}

// metadata builds the display_metadata JSON object for client rendering, or nil if empty.
// Standalone reasoning is derived on read from reasoning and commentary.
func metadata(m *sessionsv1.Message) any {
	out := map[string]any{}
	if notice := m.GetRefused(); notice != "" {
		out["content_refused"] = map[string]any{"notice": notice}
	}
	if use := m.GetDataUse(); len(use) > 0 {
		out["data_use"] = use
	}
	if typed := m.GetWithheld(); typed != "" {
		out["withheld_prompt"] = typed
	}
	if tokens := m.GetReasoningTokens(); tokens > 0 {
		out["reasoning_tokens"] = tokens
	}
	if m.GetUnreadExcerpt() {
		out["unread_excerpt"] = true
	}
	if said := m.GetCommentary(); len(said) > 0 {
		out["commentary"] = said
	}
	if kind := m.GetCategory(); kind != "" {
		out["category"] = kind
	}
	if len(m.GetReactions()) > 0 {
		reactions := make([]map[string]any, len(m.GetReactions()))
		for i, reaction := range m.GetReactions() {
			reactions[i] = map[string]any{"emoji": reaction.GetEmoji(), "author": reaction.GetAuthor(), "at": seconds(reaction.GetAt()),
				"seen": reaction.GetSeen()}
		}
		out["reactions"] = reactions
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// timings computes message timestamp statistics and inter-message gaps.
func timings(messages []*sessionsv1.Message) map[string]any {
	out := map[string]any{"source": "message_timestamps", "complete": false, "unavailable_reason": nil}
	var stamped []*sessionsv1.Message
	roles := map[string]int{}
	order := []string{}
	emitted := 0
	for _, m := range messages {
		role := Role(m)
		if _, seen := roles[role]; !seen {
			order = append(order, role)
		}
		roles[role]++
		emitted += len(m.GetToolCalls())
		if m.GetTime() != nil {
			stamped = append(stamped, m)
		}
	}
	counts := make([][2]any, 0, len(order))
	for _, role := range order {
		counts = append(counts, [2]any{role, roles[role]})
	}
	out["role_counts"] = orderedCounts(counts)
	out["tool_result_count"] = roles["tool"]
	out["tool_calls_emitted"] = emitted
	out["message_timestamps"] = map[string]int{"available": len(stamped), "missing": len(messages) - len(stamped)}
	out["available"] = len(stamped) > 0
	if len(stamped) == 0 {
		out["unavailable_reason"] = "no_timestamped_messages"
		out["first_message_at"], out["last_message_at"], out["wall_clock_ms"], out["largest_gap_ms"] = nil, nil, nil, nil
		out["intervals"] = []any{}
		return out
	}
	firstAt, lastAt := stamped[0].GetTime().AsTime(), stamped[len(stamped)-1].GetTime().AsTime()
	out["first_message_at"], out["last_message_at"] = iso(stamped[0].GetTime()), iso(stamped[len(stamped)-1].GetTime())
	out["wall_clock_ms"] = max(lastAt.Sub(firstAt).Milliseconds(), 0)
	var largest int64
	intervals := []map[string]any{}
	for i := 1; i < len(stamped); i++ {
		gap := max(stamped[i].GetTime().AsTime().Sub(stamped[i-1].GetTime().AsTime()).Milliseconds(), 0)
		largest = max(largest, gap)
		intervals = append(intervals, map[string]any{"from_message_id": stamped[i-1].GetId(), "to_message_id": stamped[i].GetId(),
			"from_role": Role(stamped[i-1]), "to_role": Role(stamped[i]), "gap_ms": gap})
	}
	out["largest_gap_ms"], out["intervals"] = largest, intervals
	return out
}

// orderedCounts marshals role counts as a JSON object preserving insertion order.
type orderedCounts [][2]any

func (o orderedCounts) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, pair := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(pair[0])
		value, _ := json.Marshal(pair[1])
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// encode marshals value to compact JSON without HTML escaping.
func encode(value any) ([]byte, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// JSONL encodes transcripts as newline-delimited JSON records.
func JSONL(transcripts []*sessionsv1.Transcript) ([]byte, error) {
	var b bytes.Buffer
	for _, t := range transcripts {
		line, err := encode(record(t))
		if err != nil {
			return nil, err
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// DefaultName builds a sanitized default export filename for a session ID and format.
func DefaultName(id, format string) string {
	kept := strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return r
		}
		return -1
	}, id)
	if kept == "" {
		kept = "session"
	}
	return "icebath_session_" + kept + "." + format
}

// shown returns transcript messages excluding system messages.
func shown(messages []*sessionsv1.Message) []*sessionsv1.Message {
	return slices.DeleteFunc(slices.Clone(messages), func(m *sessionsv1.Message) bool { return m.GetRole() == sessionsv1.Role_ROLE_SYSTEM })
}

func stamp(t *timestamppb.Timestamp) string {
	if t == nil {
		return ""
	}
	return t.AsTime().UTC().Format("2006-01-02T15:04:05Z")
}

// bullets formats session metadata into Markdown list items.
func bullets(s *sessionsv1.Session) []string {
	lines := []string{"- Session ID: `" + s.GetId() + "`"}
	if s.GetSource() != "" {
		lines = append(lines, "- Source: `"+s.GetSource()+"`")
	}
	if s.GetModel() != "" {
		lines = append(lines, "- Model: `"+s.GetModel()+"`")
	}
	if s.GetTitle() != "" {
		lines = append(lines, "- Title: "+strs.Line(s.GetTitle()))
	}
	if s.GetCreated() != nil {
		lines = append(lines, "- Started: "+stamp(s.GetCreated()))
	}
	return append(lines, fmt.Sprintf("- Messages: %d", s.GetMessages()))
}

// prompt represents a single user prompt in user-prompt exports.
type prompt struct {
	Session string `json:"session_id"`
	Index   int    `json:"index"`
	Created any    `json:"created_at"`
	Role    string `json:"role"`
	Text    string `json:"text"`
	Message int64  `json:"message_id,omitempty"`
	Event   string `json:"event_id,omitempty"`
}

func prompts(t *sessionsv1.Transcript) []prompt {
	var out []prompt
	for _, m := range t.GetMessages() {
		if m.GetRole() != sessionsv1.Role_ROLE_USER {
			continue
		}
		p := prompt{Session: t.GetSession().GetId(), Index: len(out) + 1, Role: "user", Text: m.GetText(), Message: m.GetId(), Event: m.GetPlatformId()}
		if m.GetTime() != nil {
			p.Created = stamp(m.GetTime())
		}
		out = append(out, p)
	}
	return out
}

// PromptsJSONL encodes user prompts as JSONL and returns the prompt count.
func PromptsJSONL(transcripts []*sessionsv1.Transcript) ([]byte, int, error) {
	var b bytes.Buffer
	count := 0
	for _, t := range transcripts {
		for _, p := range prompts(t) {
			line, err := encode(p)
			if err != nil {
				return nil, 0, err
			}
			b.Write(line)
			b.WriteByte('\n')
			count++
		}
	}
	return b.Bytes(), count, nil
}

// PromptsMarkdown renders user prompts as Markdown sections grouped by session.
func PromptsMarkdown(transcripts []*sessionsv1.Transcript) []byte {
	if len(transcripts) == 0 {
		return []byte("_No user prompts found._\n")
	}
	var lines []string
	level := 1
	if len(transcripts) > 1 {
		lines, level = append(lines, "# User prompts export", ""), 2
	}
	for _, t := range transcripts {
		id := t.GetSession().GetId()
		if level == 1 {
			lines = append(lines, "# User prompts for session "+id)
		} else {
			lines = append(lines, "## Session "+id)
		}
		lines = append(append(lines, bullets(t.GetSession())...), "")
		list := prompts(t)
		if len(list) == 0 {
			lines = append(lines, "_No user prompts found._", "")
		}
		for _, p := range list {
			created := "timestamp unavailable"
			if p.Created != nil {
				created = p.Created.(string)
			}
			lines = append(lines, fmt.Sprintf("%s %d. %s", strings.Repeat("#", level+1), p.Index, created))
			if p.Message != 0 {
				lines = append(lines, fmt.Sprintf("Message ID: `%d`", p.Message))
			}
			lines = append(lines, "", p.Text, "")
		}
	}
	return []byte(strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n")
}

var slugUnsafe = lazyRegexp(`[^A-Za-z0-9._-]+`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// FileName returns the Markdown/QMD filename for s, truncating the title slug to 60 bytes
// so the full name stays well under typical 255-byte filesystem limits.
func FileName(s *sessionsv1.Session, format string) string {
	slug := strs.Head(strings.ToLower(strings.Trim(slugUnsafe().ReplaceAllString(strings.TrimSpace(s.GetTitle()), "-"), ".-_")), 60)
	return s.GetId() + "-" + cmp.Or(slug, "session") + "." + format
}

const digestPlaceholder = "__SHA256_PLACEHOLDER__"

var digestLine = lazyRegexp("- SHA256 of exported body: `([0-9a-f]{64})`")

func frontValue(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprint(v)
	case int, int64, float64, []string:
		data, _ := json.Marshal(v)
		return string(data)
	}
	data, _ := encode(fmt.Sprint(value))
	return string(data)
}

// Memory renders a verified Markdown or QMD export for a session or its compaction lineage (oldest first)
// and returns the exported bytes and total message count.
func Memory(segments []*sessionsv1.Transcript, format string, at time.Time) ([]byte, int) {
	head := segments[len(segments)-1].GetSession()
	root := segments[0].GetSession()
	count := 0
	for _, t := range segments {
		count += len(t.GetMessages())
	}
	pairs := [][2]any{{"session_id", head.GetId()}, {"title", strs.Nullable(head.GetTitle())}, {"source", head.GetSource()},
		{"created_at", cmpAny(iso(root.GetCreated()), "")}, {"updated_at", cmpAny(iso(head.GetUpdated()), "")}, {"ended_at", cmpAny(iso(head.GetEnded()), "")},
		{"model", strs.Nullable(head.GetModel())}, {"provider", strs.Nullable(head.GetProvider())}, {"cwd", strs.Nullable(head.GetDirectory())},
		{"archived", head.GetArchived()}, {"message_count", count}, {"tool_call_count", head.GetToolCalls()}}
	if len(segments) > 1 {
		ids := make([]string, len(segments))
		for i, t := range segments {
			ids[i] = t.GetSession().GetId()
		}
		pairs = append(pairs, [2]any{"lineage_session_ids", ids})
	}
	exported := at.UTC().Format("2006-01-02T15:04:05.000000Z")
	pairs = append(pairs, [2]any{"format", format}, [2]any{"exported_at", exported}, [2]any{"exporter", "icebath sessions export (md/qmd) v1"})
	front := []string{"---"}
	for _, pair := range pairs {
		front = append(front, pair[0].(string)+": "+frontValue(pair[1]))
	}
	front = append(front, "---")
	blocks := []string{strings.Join(front, "\n"), "# " + cmp.Or(head.GetTitle(), head.GetId()), "Session ID: `" + head.GetId() + "`"}
	if head.GetSource() != "" {
		blocks = append(blocks, "Source: `"+head.GetSource()+"`")
	}
	if head.GetDirectory() != "" {
		blocks = append(blocks, "Working directory: `"+head.GetDirectory()+"`")
	}
	blocks = append(blocks, "## Messages")
	if count == 0 {
		blocks[len(blocks)-1] += "\n\n_No messages in this session._"
	}
	var calls []map[string]any
	for _, t := range segments {
		if len(segments) > 1 {
			blocks = append(blocks, "## Compression segment: "+t.GetSession().GetId())
		}
		for _, m := range t.GetMessages() {
			role := Role(m)
			heading := "### " + strs.Capital(role)
			if m.GetRole() == sessionsv1.Role_ROLE_TOOL && m.GetToolName() != "" {
				heading = "### Tool: " + m.GetToolName()
			}
			if m.GetTime() != nil {
				heading += " · " + iso(m.GetTime()).(string)
			}
			blocks = append(blocks, heading, strings.TrimRight(m.GetText(), " \t\n"))
			for _, notice := range flagged(m) {
				blocks = append(blocks, "> "+notice)
			}
			for _, call := range m.GetToolCalls() {
				calls = append(calls, map[string]any{"id": call.GetId(), "type": "function", "function": map[string]any{"name": call.GetName(), "arguments": call.GetArguments()}})
			}
		}
	}
	if len(calls) > 0 {
		data, _ := json.MarshalIndent(calls, "", "  ")
		blocks = append(blocks, "## Tool calls", "```json\n"+string(data)+"\n```")
	}
	blocks = append(blocks, "## Export verification", strings.Join([]string{
		"- Session id: `" + head.GetId() + "`",
		fmt.Sprintf("- Exported messages: `%d`", count),
		fmt.Sprintf("- Source DB message count at export: `%d`", head.GetMessages()),
		"- Exported at: `" + exported + "`",
		"- SHA256 of exported body: `" + digestPlaceholder + "`",
	}, "\n"))
	body := strings.TrimRight(strings.Join(blocks, "\n\n"), " \t\n") + "\n"
	sum := sha256.Sum256([]byte(strings.ReplaceAll(body, "`"+digestPlaceholder+"`", "`pending`")))
	return []byte(strings.ReplaceAll(body, digestPlaceholder, hex.EncodeToString(sum[:]))), count
}

// Verify checks that data is valid UTF-8, matches its embedded SHA-256 digest, and matches id and count.
func Verify(data []byte, id string, count int) error {
	if !utf8.Valid(data) {
		return errors.New("file is not valid UTF-8")
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	match := digestLine().FindStringSubmatch(text)
	if match == nil {
		return errors.New("missing SHA-256 verification line")
	}
	sum := sha256.Sum256([]byte(strings.Replace(text, match[0], "- SHA256 of exported body: `pending`", 1)))
	switch {
	case hex.EncodeToString(sum[:]) != match[1]:
		return errors.New("SHA-256 digest does not match file content")
	case !strings.Contains(text, fmt.Sprintf("- Exported messages: `%d`", count)):
		return errors.New("exported message count does not match session")
	case !strings.Contains(text, "- Session id: `"+id+"`"):
		return errors.New("file belongs to a different session")
	}
	return nil
}

// ManifestLine builds a JSONL manifest entry for an exported file.
func ManifestLine(head *sessionsv1.Session, lineage []string, format, path string, count int, data []byte, at time.Time) ([]byte, error) {
	sum := sha256.Sum256(data)
	if len(lineage) == 0 {
		lineage = []string{head.GetId()}
	}
	line, err := json.Marshal(map[string]any{"exported_at": float64(at.UnixNano()) / 1e9, "format": format, "lineage_session_ids": lineage,
		"message_count": count, "path": path, "session_id": head.GetId(), "sha256": hex.EncodeToString(sum[:])})
	return append(line, '\n'), err
}

func cmpAny(value any, fallback string) any {
	if value == nil {
		return fallback
	}
	return value
}
