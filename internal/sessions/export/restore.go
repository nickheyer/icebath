package export

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lineCap caps the byte length of a single JSONL backup line.
const lineCap = sessions.ImportMaxTotalBytes

// byteOrderMark is the optional UTF-8 BOM prefix on text files.
var byteOrderMark = []byte{0xEF, 0xBB, 0xBF}

// roleOf maps export role strings to proto Role enums.
var roleOf = sync.OnceValue(func() map[string]sessionsv1.Role {
	return map[string]sessionsv1.Role{"user": sessionsv1.Role_ROLE_USER, "assistant": sessionsv1.Role_ROLE_ASSISTANT, "tool": sessionsv1.Role_ROLE_TOOL,
		"system": sessionsv1.Role_ROLE_SYSTEM}
})

// Backup indexes a JSONL backup in two streaming passes so the file is never loaded into memory at once.
type Backup struct {
	source io.ReaderAt
	lines  []backupLine
	// Problems lists lines that failed validation in file order; restore aborts if non-empty.
	Problems []LineProblem
}

type backupLine struct {
	offset               int64
	length               int
	number               int
	id, parent, relation string
}

// LineProblem describes a validation error on a 1-based line in a backup file.
type LineProblem struct {
	Line    int
	Session string
	Error   string
}

// String formats the line problem for display.
func (p LineProblem) String() string {
	if p.Session != "" {
		return fmt.Sprintf("Line %d, session %s: %s", p.Line, p.Session, p.Error)
	}
	return fmt.Sprintf("Line %d: %s", p.Line, p.Error)
}

// ReadBackup streams a JSONL backup of size bytes from source, validating lines in batches of sessions.ImportMaxSessions.
// Blank lines are skipped; invalid JSON, oversized lines, and import-rule failures are recorded in Problems.
func ReadBackup(source io.ReaderAt, size int64) (*Backup, error) {
	b := &Backup{source: source}
	reader := bufio.NewReaderSize(io.NewSectionReader(source, 0, size), 64<<10)
	var check sessions.ImportCheck
	var offset int64
	held := 0
	for number := 1; ; number++ {
		raw, taken, fits, err := readLine(reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		start := offset
		offset += taken
		text := bytes.TrimSpace(bytes.TrimPrefix(raw, byteOrderMark))
		if fits && len(text) == 0 {
			continue
		}
		// Group every non-empty line into fixed-size import batches for validation.
		if held%sessions.ImportMaxSessions == 0 {
			check = sessions.ImportCheck{}
		}
		held++
		if !fits {
			b.Problems = append(b.Problems, LineProblem{Line: number, Error: fmt.Sprintf("Line exceeds the %s maximum size for a backup record.",
				strs.Bytes(lineCap))})
			continue
		}
		decoded, err := jsonx.DecodeLoose(text)
		if err != nil {
			b.Problems = append(b.Problems, LineProblem{Line: number, Error: "Invalid JSON. " + strs.Sentence(err.Error())})
			continue
		}
		item, problem := check.Check(decoded)
		if problem != nil {
			b.Problems = append(b.Problems, LineProblem{Line: number, Session: problem.SessionID, Error: problem.Error})
			continue
		}
		id := textOf(item.Session, "id")
		if refusal := unstorable(item); refusal != "" {
			b.Problems = append(b.Problems, LineProblem{Line: number, Session: id, Error: refusal})
			continue
		}
		parent, _ := item.Session.Value("parent_session_id").(string)
		relation, _ := item.Session.Value("relation").(string)
		b.lines = append(b.lines, backupLine{offset: start, length: len(raw), number: number, id: id, parent: strings.TrimSpace(parent),
			relation: relation})
	}
	return b, nil
}

// readLine reads one newline-delimited line, returning it without '\n', the total byte count consumed,
// and false if the line exceeded lineCap (discarding its bytes). Returns io.EOF only when at EOF with 0 bytes read.
func readLine(r *bufio.Reader) ([]byte, int64, bool, error) {
	var line []byte
	var taken int64
	fits := true
	for {
		chunk, err := r.ReadSlice('\n')
		taken += int64(len(chunk))
		if fits {
			line = append(line, chunk...)
			if len(bytes.TrimSuffix(line, []byte("\n"))) > lineCap {
				fits, line = false, nil
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && taken == 0:
			return nil, 0, true, io.EOF
		case err != nil && !errors.Is(err, io.EOF):
			return nil, taken, fits, err
		}
		return bytes.TrimSuffix(line, []byte("\n")), taken, fits, nil
	}
}

// Sessions returns the number of valid restorable sessions in the backup.
func (b *Backup) Sessions() int {
	return len(b.lines)
}

// Batches streams validated transcripts in topological dependency order, keeping each compaction chain
// in a single batch of at least size (when available). Stops on callback error or file modification.
func (b *Backup) Batches(size int, each func([]*sessionsv1.Transcript) error) error {
	order, group := b.order()
	var batch []*sessionsv1.Transcript
	for at, i := range order {
		line := b.lines[i]
		raw := make([]byte, line.length)
		if n, err := b.source.ReadAt(raw, line.offset); n < line.length {
			return fmt.Errorf("Failed to re-read line %d of the backup; restore stopped. %s", line.number,
				strs.Sentence(cmp.Or(err, io.ErrUnexpectedEOF).Error()))
		}
		decoded, err := jsonx.DecodeLoose(bytes.TrimSpace(bytes.TrimPrefix(raw, byteOrderMark)))
		var check sessions.ImportCheck
		var item sessions.ImportItem
		var problem *sessions.ImportProblem
		if err == nil {
			item, problem = check.Check(decoded)
		}
		if err != nil || problem != nil || unstorable(item) != "" {
			return fmt.Errorf("Line %d of the backup changed during restore; restore stopped.", line.number)
		}
		batch = append(batch, TranscriptOf(item))
		if len(batch) < size || at+1 < len(order) && group[order[at+1]] == group[i] {
			continue
		}
		if err := each(batch); err != nil {
			return err
		}
		batch = nil
	}
	if len(batch) == 0 {
		return nil
	}
	return each(batch)
}

// order returns line indices sorted so parents precede children and compaction chains stay grouped together.
func (b *Backup) order() ([]int, []int) {
	first := map[string]int{}
	for i, line := range b.lines {
		if _, ok := first[line.id]; !ok {
			first[line.id] = i
		}
	}
	parentOf := func(i int) (int, bool) {
		if b.lines[i].parent == "" {
			return 0, false
		}
		p, ok := first[b.lines[i].parent]
		return p, ok && p != i
	}
	placed := make([]bool, len(b.lines))
	ordered := make([]int, 0, len(b.lines))
	var place func(i int, seen map[int]bool)
	place = func(i int, seen map[int]bool) {
		if placed[i] || seen[i] {
			return
		}
		seen[i] = true
		if p, ok := parentOf(i); ok {
			place(p, seen)
		}
		placed[i] = true
		ordered = append(ordered, i)
	}
	for i := range b.lines {
		place(i, map[int]bool{})
	}
	group := make([]int, len(b.lines))
	for i := range b.lines {
		root, seen := i, map[int]bool{i: true}
		for b.lines[root].relation == sessions.RelationContinuation {
			p, ok := parentOf(root)
			if !ok || seen[p] {
				break
			}
			seen[p], root = true, p
		}
		group[i] = root
	}
	members := map[int][]int{}
	var roots []int
	for _, i := range ordered {
		if _, ok := members[group[i]]; !ok {
			roots = append(roots, group[i])
		}
		members[group[i]] = append(members[group[i]], i)
	}
	out := make([]int, 0, len(ordered))
	for _, root := range roots {
		out = append(out, members[root]...)
	}
	return out, group
}

// TranscriptOf converts a validated import entry into a Transcript proto, coercing numeric,
// boolean, cost, and timestamp fields leniently to match store import behavior.
func TranscriptOf(item sessions.ImportItem) *sessionsv1.Transcript {
	o := item.Session
	id := textOf(o, "id")
	started := instant(o, "started_at", id, "session.started_at")
	messages := make([]*sessionsv1.Message, len(item.Messages))
	for i, raw := range item.Messages {
		messages[i] = messageOf(raw, id, i)
	}
	session := &sessionsv1.Session{Id: id, Profile: textOf(o, "profile_name"), Source: textOf(o, "source"), Surface: textOf(o, "surface"),
		Relation: textOf(o, "relation"), ConversationId: textOf(o, "conversation_id"), Account: textOf(o, "account"), Effort: textOf(o, "effort"),
		Speed: textOf(o, "speed"), RouteFrom: textOf(o, "route_from"), SubagentId: textOf(o, "subagent_id"), TranscriptPath: textOf(o, "transcript_path"),
		Model: textOf(o, "model"), ModelConfig: textOf(o, "model_config"), ParentId: strings.TrimSpace(textOf(o, "parent_session_id")),
		Created: started, Ended: endOf(o, started, messages), EndReason: textOf(o, "end_reason"), Messages: whole(o, "message_count"),
		ToolCalls: whole(o, "tool_call_count"), Directory: textOf(o, "cwd"), GitBranch: textOf(o, "git_branch"), GitRoot: textOf(o, "git_repo_root"),
		Provider: textOf(o, "billing_provider"), BaseUrl: textOf(o, "billing_base_url"), BillingMode: textOf(o, "billing_mode"),
		Title: textOf(o, "title"), TitleSource: textOf(o, "title_source"), Updated: instant(o, "last_activity_at", id, "session.last_activity_at"),
		Activity: textOf(o, "last_activity_description"), LastActivityProvenance: sessions.NormalizeProvenance(textOf(o, "last_activity_provenance")),
		Rewinds: whole(o, "rewind_count"), Archived: flag(o, "archived", false), AutoArchived: flag(o, "auto_archived", false),
		Pinned: flag(o, "pinned", false), Hidden: flag(o, "hidden", false), ApprovalMode: modeOf(o),
		Read: instant(o, "last_read_at", id, "session.last_read_at"), ProjectId: textOf(o, "project_id"), ProjectDetached: o.Value("project_id") == "",
		TransportProfile: textOf(o, "transport_profile"), ForkAfterRowId: whole(o, "fork_after_row_id"),
		Peer: &sessionsv1.Peer{UserId: textOf(o, "user_id"), SessionKey: textOf(o, "session_key"), ChatId: textOf(o, "chat_id"),
			ChatType: textOf(o, "chat_type"), ThreadId: textOf(o, "thread_id"), DisplayName: textOf(o, "display_name"), Origin: textOf(o, "origin_json")},
		Usage: usageOf(o)}
	var tools []string
	for _, name := range entries(o.Value("tool_names")) {
		if name != "" {
			tools = append(tools, name)
		}
	}
	return &sessionsv1.Transcript{Session: session, SystemPrompt: textOf(o, "system_prompt"), Tools: tools, Messages: messages}
}

// endOf returns the session end timestamp if trusted, or falls back to the latest session/message timestamp
// (or now) so an ended session remains marked as ended.
func endOf(o *jsonx.Object, started *timestamppb.Timestamp, messages []*sessionsv1.Message) *timestamppb.Timestamp {
	value := o.Value("ended_at")
	if value == nil {
		return nil
	}
	at, err := jsonx.PyFloat(value)
	if err != nil || math.IsNaN(at) || math.IsInf(at, 0) {
		return nil
	}
	if sessions.Trusted(at) {
		return timestamppb.New(unix(at))
	}
	latest := started
	for _, m := range messages {
		if m.GetTime() != nil && (latest == nil || m.GetTime().AsTime().After(latest.AsTime())) {
			latest = m.GetTime()
		}
	}
	if latest == nil {
		return timestamppb.Now()
	}
	return latest
}

// usageOf parses token and cost fields from a backup object.
func usageOf(o *jsonx.Object) *sessionsv1.Usage {
	return &sessionsv1.Usage{Input: whole(o, "input_tokens"), Output: whole(o, "output_tokens"), CacheRead: whole(o, "cache_read_tokens"),
		CacheWrite: whole(o, "cache_write_tokens"), Reasoning: whole(o, "reasoning_tokens"), ApiCalls: whole(o, "api_call_count"),
		EstimatedCost: cost(o, "estimated_cost_usd"), ActualCost: cost(o, "actual_cost_usd"), Billed: billed(o, "actual_cost_usd"), CostStatus: textOf(o, "cost_status"),
		CostSource: textOf(o, "cost_source"), PricingVersion: textOf(o, "pricing_version"), Tier: textOf(o, "tier"), Mode: textOf(o, "billing_mode")}
}

// messageOf parses a single message object from a normalized import entry.
func messageOf(o *jsonx.Object, session string, index int) *sessionsv1.Message {
	role, _ := o.Value("role").(string)
	m := &sessionsv1.Message{Id: whole(o, "id"), Role: roleOf()[role], ToolCallId: textOf(o, "tool_call_id"), ToolName: textOf(o, "tool_name"),
		Time: instant(o, "timestamp", session, "session.messages["+strconv.Itoa(index)+"].timestamp"), Tokens: whole(o, "token_count"),
		FinishReason: textOf(o, "finish_reason"), Reasoning: cmp.Or(textOf(o, "reasoning"), textOf(o, "reasoning_content")),
		PlatformId: textOf(o, "platform_message_id"), Sent: textOf(o, "api_content"), Display: textOf(o, "display_kind"),
		Uid: keptText(o.Value("message_uid")), Absorbed: uidList(entries(o.Value("absorbed_message_uids"))), Failed: flag(o, "failed", false),
		ModelOnly: flag(o, "model_only", false), Summary: flag(o, "_compressed_summary", false), Shown: textOf(o, "shown"),
		ToolCallUid: keptText(o.Value("tool_call_uid")), Observed: flag(o, "observed", false), Once: textOf(o, "once_key"),
		Admission: textOf(o, "admission"), EffectDisposition: textOf(o, "effect_disposition")}
	// Inactive messages are either compacted or removed by rewind.
	if !flag(o, "active", true) {
		m.Compacted = flag(o, "compacted", false)
		m.Removed = !m.Compacted
	}
	m.Text, m.Media = contentOf(o.Value("content"))
	uids := entries(o.Value("tool_call_uids"))
	for i, call := range toolCalls(o.Value("tool_calls")) {
		if i < len(uids) {
			call.Uid = uids[i]
		}
		m.ToolCalls = append(m.ToolCalls, call)
	}
	// Parse display_metadata fields matching the store's column decoding rules.
	if held := objectOf(o.Value("display_metadata")); held != nil {
		if refused := objectOf(held.Value("content_refused")); refused != nil {
			m.Refused = textOf(refused, "notice")
		}
		m.DataUse, m.Commentary = listTexts(held.Value("data_use")), listTexts(held.Value("commentary"))
		m.Withheld, _ = held.Value("withheld_prompt").(string)
		m.Category, _ = held.Value("category").(string)
		if tokens, ok := held.Value("reasoning_tokens").(int64); ok && tokens > 0 {
			m.ReasoningTokens = tokens
		}
		m.UnreadExcerpt = held.Value("unread_excerpt") == true
		for _, raw := range listOf(held.Value("reactions")) {
			if reaction := objectOf(raw); reaction != nil {
				m.Reactions = append(m.Reactions, &sessionsv1.Reaction{Emoji: textOf(reaction, "emoji"), Author: textOf(reaction, "author"),
					At:   instant(reaction, "at", session, "session.messages["+strconv.Itoa(index)+"].display_metadata.reactions.at"),
					Seen: flag(reaction, "seen", false)})
			}
		}
	}
	// Top-level data_use overrides display_metadata.data_use when display_metadata is an object or nil.
	switch o.Value("display_metadata").(type) {
	case nil, *jsonx.Object:
		if use := listTexts(o.Value("data_use")); len(use) > 0 {
			m.DataUse = use
		}
	}
	if spent := objectOf(o.Value("spent")); spent != nil {
		m.Spent = usageOf(spent)
	}
	for _, raw := range listOf(o.Value("injections")) {
		if found := objectOf(raw); found != nil {
			injection := &sessionsv1.Injection{From: textOf(found, "from"), Did: textOf(found, "did")}
			for _, threat := range entries(found.Value("threats")) {
				if threat != "" {
					injection.Threats = append(injection.Threats, threat)
				}
			}
			m.Injections = append(m.Injections, injection)
		}
	}
	if carriers := objectOf(o.Value("carriers")); carriers != nil {
		for _, key := range carriers.Keys() {
			if data, ok := bytesOf(carriers.Value(key)); ok {
				if m.Carriers == nil {
					m.Carriers = map[string][]byte{}
				}
				m.Carriers[key] = data
			}
		}
	}
	for _, raw := range listOf(o.Value("media")) {
		if item := objectOf(raw); item != nil {
			if data, ok := bytesOf(item.Value("data")); ok {
				m.Media = append(m.Media, &sessionsv1.Media{MimeType: textOf(item, "mime_type"), Data: data})
			}
		}
	}
	for _, raw := range listOf(o.Value("attachments")) {
		if item := objectOf(raw); item != nil {
			m.Attachments = append(m.Attachments, &sessionsv1.Attachment{Reference: textOf(item, "reference"), Tokens: whole(item, "tokens"),
				Failure: textOf(item, "failure")})
		}
	}
	return m
}

// contentOf extracts text and inline data-URL images from a string or multipart content array.
func contentOf(content any) (string, []*sessionsv1.Media) {
	switch v := content.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case []any:
		var texts []string
		var media []*sessionsv1.Media
		for _, part := range v {
			if text, ok := part.(string); ok {
				texts = append(texts, text)
				continue
			}
			object := objectOf(part)
			switch kind, _ := object.Value("type").(string); kind {
			case "text", "input_text", "output_text":
				if text, ok := object.Value("text").(string); ok {
					texts = append(texts, text)
					continue
				}
			case "image_url", "input_image":
				if item, ok := inlineImage(object.Value("image_url")); ok {
					media = append(media, item)
					continue
				}
			}
			texts = append(texts, jsonText(part))
		}
		return strings.Join(texts, "\n"), media
	}
	return jsonText(content), nil
}

// inlineImage decodes an inline base64 data URL from an image_url string or {url: ...} object.
func inlineImage(value any) (*sessionsv1.Media, bool) {
	address, ok := value.(string)
	if object := objectOf(value); object != nil {
		address, ok = object.Value("url").(string)
	}
	if !ok || !strings.HasPrefix(address, "data:") {
		return nil, false
	}
	head, encoded, found := strings.Cut(strings.TrimPrefix(address, "data:"), ",")
	mime, isBase64 := strings.CutSuffix(head, ";base64")
	if !found || !isBase64 {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	return &sessionsv1.Media{MimeType: mime, Data: data}, true
}

// jsonText marshals value as compact JSON preserving non-ASCII characters, returning "" on error.
func jsonText(value any) string {
	data, err := jsonx.Dumps(value, jsonx.Style{Compact: true, Unicode: true})
	if err != nil {
		return ""
	}
	return string(data)
}

// toolCalls parses a tool_calls array (or JSON string encoding one), returning nil if malformed.
func toolCalls(value any) []*sessionsv1.ToolCall {
	items, ok := listOrText(value)
	if !ok {
		return nil
	}
	calls := make([]*sessionsv1.ToolCall, 0, len(items))
	for _, item := range items {
		call := &sessionsv1.ToolCall{}
		if item != nil {
			object, isObject := item.(*jsonx.Object)
			if !isObject {
				return nil
			}
			function, isFunction := object.Value("function").(*jsonx.Object)
			if !isFunction && object.Value("function") != nil {
				return nil
			}
			for _, field := range []struct {
				from *jsonx.Object
				key  string
				to   *string
			}{{object, "id", &call.Id}, {function, "name", &call.Name}, {function, "arguments", &call.Arguments}} {
				held := field.from.Value(field.key)
				if text, isText := held.(string); isText {
					*field.to = text
				} else if held != nil {
					return nil
				}
			}
		}
		calls = append(calls, call)
	}
	return calls
}

// entries parses a JSON string array (or JSON-encoded array string), substituting "" for non-string items.
func entries(value any) []string {
	items, ok := listOrText(value)
	if !ok {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i], _ = item.(string)
	}
	return out
}

// listOrText decodes a JSON array or a JSON string containing an array.
func listOrText(value any) ([]any, bool) {
	if text, ok := value.(string); ok {
		decoded, err := jsonx.DecodeLoose([]byte(text))
		if err != nil {
			return nil, false
		}
		value = decoded
	}
	items, ok := value.([]any)
	return items, ok
}

// listTexts extracts string elements from a slice in order.
func listTexts(value any) []string {
	var out []string
	for _, item := range listOf(value) {
		if use, ok := item.(string); ok {
			out = append(out, use)
		}
	}
	return out
}

// listOf returns value as []any, or nil otherwise.
func listOf(value any) []any {
	items, _ := value.([]any)
	return items
}

// objectOf decodes a *jsonx.Object or a JSON string encoding one.
func objectOf(value any) *jsonx.Object {
	if text, ok := value.(string); ok {
		decoded, err := jsonx.DecodeLoose([]byte(text))
		if err != nil {
			return nil
		}
		value = decoded
	}
	object, _ := value.(*jsonx.Object)
	return object
}

// bytesOf decodes a base64-encoded string into bytes.
func bytesOf(value any) ([]byte, bool) {
	text, ok := value.(string)
	if !ok {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(text)
	return data, err == nil
}

// keptText returns value as a string, or "" if it is not a string so the store assigns a fresh UID.
func keptText(value any) string {
	text, _ := value.(string)
	return text
}

// textOf extracts a string or integer ID as text, returning "" for other types.
func textOf(o *jsonx.Object, key string) string {
	switch v := o.Value(key).(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case *big.Int:
		return v.String()
	}
	return ""
}

// whole parses an integer field within the signed 64-bit range, returning 0 if missing, invalid, or out of range.
func whole(o *jsonx.Object, key string) int64 {
	value := o.Value(key)
	if value == nil {
		return 0
	}
	n, err := jsonx.PyInt(value)
	if err != nil || !n.IsInt64() {
		return 0
	}
	return n.Int64()
}

// cost parses a finite float field, returning 0 if missing or non-finite.
func cost(o *jsonx.Object, key string) float64 {
	value := o.Value(key)
	if value == nil {
		return 0
	}
	f, err := jsonx.PyFloat(value)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return f
}

// billed reports whether key contains a finite float value representing an explicit billed cost.
func billed(o *jsonx.Object, key string) bool {
	value := o.Value(key)
	if value == nil {
		return false
	}
	f, err := jsonx.PyFloat(value)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// modeOf returns the approval mode for a restored session. When approval_mode is present and valid
// (manual, smart, off, or null), it takes precedence over the boolean yolo flag. Otherwise, exports without
// a valid approval_mode fall back to yolo (returning off, or empty to inherit the profile mode).
func modeOf(o *jsonx.Object) string {
	if value, has := o.Get("approval_mode"); has {
		switch mode, _ := value.(string); {
		case value == nil:
			return ""
		case mode == approvalsconfig.Manual, mode == approvalsconfig.Smart, mode == approvalsconfig.Off:
			return mode
		}
	}
	if flag(o, "yolo", false) {
		return approvalsconfig.Off
	}
	return ""
}

// flag parses a boolean integer flag, returning fallback if missing or unparseable.
func flag(o *jsonx.Object, key string, fallback bool) bool {
	value := o.Value(key)
	if value == nil {
		return fallback
	}
	n, err := jsonx.PyInt(value)
	if err != nil {
		return fallback
	}
	return n.Sign() != 0
}

// instant parses a timestamp within the import trust window, logging warnings with session and field context.
func instant(o *jsonx.Object, key, session, field string) *timestamppb.Timestamp {
	value := o.Value(key)
	if value == nil {
		return nil
	}
	at, ok := sessions.StoredInstant(value, session, field)
	if !ok {
		return nil
	}
	return timestamppb.New(unix(at))
}

// unix converts fractional Unix seconds to time.Time rounded to the nearest nanosecond.
func unix(seconds float64) time.Time {
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(math.Round(fraction*1e9)))
}

// uidList deduplicates UIDs while preserving order and dropping empty strings.
func uidList(uids []string) []string {
	var out []string
	for _, uid := range uids {
		if uid != "" && !slices.Contains(out, uid) {
			out = append(out, uid)
		}
	}
	return out
}
