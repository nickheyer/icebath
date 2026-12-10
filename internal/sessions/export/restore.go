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
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// lineCap caps the bytes of one backup line. A session holds at most sessions.ImportMaxSessionBytes without its timings, and the timings
// of the most messages a session holds stay far below the rest of this cap, so a longer line is no session of a backup and is never read
// into memory whole
const lineCap = sessions.ImportMaxTotalBytes

// byteOrderMark is the UTF-8 byte order mark, which an editor may put before the first line of a text file
var byteOrderMark = []byte{0xEF, 0xBB, 0xBF}

// Roles of messages by the name exports give them
var roleOf = map[string]sessionsv1.Role{"user": sessionsv1.Role_ROLE_USER, "assistant": sessionsv1.Role_ROLE_ASSISTANT, "tool": sessionsv1.Role_ROLE_TOOL,
	"system": sessionsv1.Role_ROLE_SYSTEM}

// Backup is a JSONL backup read through once: where the line of each session that can be restored is, and the problem of each line that
// can't. A restore reads it in two passes, so the file is never in memory whole: ReadBackup checks every line, and Batches reads the lines
// again in the order they are imported
type Backup struct {
	source io.ReaderAt
	lines  []backupLine
	// Problems lists each line that can't be restored as it is, in file order. A restore writes nothing while it holds any
	Problems []LineProblem
}

// backupLine is where a session line of a backup is and what places it: its session id, the id of the session it came from and how it
// came from it
type backupLine struct {
	offset               int64
	length               int
	number               int
	id, parent, relation string
}

// LineProblem is a backup line that can't be restored as it is. Line counts from one, Session is the line's session id, empty when the
// line names none, and Error is the sentence for what is wrong
type LineProblem struct {
	Line    int
	Session string
	Error   string
}

// String returns the problem as the line a restore shows for it.
func (p LineProblem) String() string {
	if p.Session != "" {
		return fmt.Sprintf("Line %d, session %s: %s", p.Line, p.Session, p.Error)
	}
	return fmt.Sprintf("Line %d: %s", p.Line, p.Error)
}

// ReadBackup reads a JSONL backup of size bytes from source and checks every line as an import payload entry: each run of at most
// sessions.ImportMaxSessions sessions is one payload, with its own totals and ids, as sessions.ImportCheck counts them. A blank line is
// skipped. A line that is no JSON, a line longer than any session line, an entry the payload checks refuse and an entry with a value the
// store can't keep each give a problem of their own, so the problems name every line to fix. The error is for a source that can't be read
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
		// Every line that holds something is one entry of its payload, so the payloads of a file are the same whatever its lines hold
		if held%sessions.ImportMaxSessions == 0 {
			check = sessions.ImportCheck{}
		}
		held++
		if !fits {
			b.Problems = append(b.Problems, LineProblem{Line: number, Error: fmt.Sprintf("The line is longer than %s, more than a session "+
				"line of a backup holds.", strs.Bytes(lineCap))})
			continue
		}
		decoded, err := jsonx.DecodeLoose(text)
		if err != nil {
			b.Problems = append(b.Problems, LineProblem{Line: number, Error: "The line can't be read as JSON. " + strs.Sentence(err.Error())})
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

// readLine reads one line through its line feed. It returns the line without the feed, the bytes the line took in the file with the feed,
// and false with no line for a line longer than lineCap, which it reads past without keeping it. io.EOF comes back only when nothing was
// left to read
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

// Sessions returns how many sessions the backup holds that can be restored.
func (b *Backup) Sessions() int {
	return len(b.lines)
}

// Batches reads the sessions of the backup again and hands them to each, at least size at a time where the backup has that many left,
// as transcripts the store imports. A session comes after the session it continues or came from, so the store finds the parent of each
// session it imports, and the sessions of one compression chain go in one batch, so the store never sees a chain end without the
// continuation that follows it. Batches stops at the first error each returns, and at a line that changed since ReadBackup checked it
func (b *Backup) Batches(size int, each func([]*sessionsv1.Transcript) error) error {
	order, group := b.order()
	var batch []*sessionsv1.Transcript
	for at, i := range order {
		line := b.lines[i]
		raw := make([]byte, line.length)
		if n, err := b.source.ReadAt(raw, line.offset); n < line.length {
			return fmt.Errorf("Line %d of the backup could not be read again, so the restore stopped there. %s", line.number,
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
			return fmt.Errorf("Line %d of the backup changed while it was restored, so the restore stopped there.", line.number)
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

// order returns the lines in the order a restore imports them, and the group of each line: the line of the session that starts its
// compression chain. A line comes after the line of the session it came from, and the lines of one group come together in that order. A
// loop of parents keeps the order the lines come in. Where several lines hold one session id, the first of them is the one sessions find
// as their parent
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

// TranscriptOf returns the transcript of an import entry that passed the checks. The values the checks leave open are read as upstream's
// import writes them: an integer column takes 0 for a value int() can't read inside the signed 64-bit range, a cost takes 0 for a value
// float() can't read as a finite number, a flag is on for a value int() reads as anything but 0, and a time is kept only inside the trust
// window. A billed cost the line holds as null stays missing, and a project id given as empty text is a session the user took out of every
// project. A lenient read keeps the rest of a line where one value has the wrong shape, as the store reads its own columns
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
		Pinned: flag(o, "pinned", false), Hidden: flag(o, "hidden", false), Yolo: flag(o, "yolo", false),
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

// endOf returns when the session ended: its ended_at when the store trusts it, nil when it has none or none float() reads as a finite
// number, and for a finite end outside the trust window the latest time the session shows, its start or a message, else now, so a session
// that ended still reads as ended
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

// usageOf returns the tokens and costs the object holds under the column names a backup writes them with
func usageOf(o *jsonx.Object) *sessionsv1.Usage {
	return &sessionsv1.Usage{Input: whole(o, "input_tokens"), Output: whole(o, "output_tokens"), CacheRead: whole(o, "cache_read_tokens"),
		CacheWrite: whole(o, "cache_write_tokens"), Reasoning: whole(o, "reasoning_tokens"), ApiCalls: whole(o, "api_call_count"),
		EstimatedCost: cost(o, "estimated_cost_usd"), ActualCost: cost(o, "actual_cost_usd"), Billed: billed(o, "actual_cost_usd"), CostStatus: textOf(o, "cost_status"),
		CostSource: textOf(o, "cost_source"), PricingVersion: textOf(o, "pricing_version"), Tier: textOf(o, "tier"), Mode: textOf(o, "billing_mode")}
}

// messageOf returns the message at index of the session's normalized messages
func messageOf(o *jsonx.Object, session string, index int) *sessionsv1.Message {
	role, _ := o.Value("role").(string)
	m := &sessionsv1.Message{Id: whole(o, "id"), Role: roleOf[role], ToolCallId: textOf(o, "tool_call_id"), ToolName: textOf(o, "tool_name"),
		Time: instant(o, "timestamp", session, "session.messages["+strconv.Itoa(index)+"].timestamp"), Tokens: whole(o, "token_count"),
		FinishReason: textOf(o, "finish_reason"), Reasoning: cmp.Or(textOf(o, "reasoning"), textOf(o, "reasoning_content")),
		PlatformId: textOf(o, "platform_message_id"), Sent: textOf(o, "api_content"), Display: textOf(o, "display_kind"),
		Uid: keptText(o.Value("message_uid")), Absorbed: uidList(entries(o.Value("absorbed_message_uids"))), Failed: flag(o, "failed", false),
		ModelOnly: flag(o, "model_only", false), Summary: flag(o, "_compressed_summary", false), Shown: textOf(o, "shown"),
		ToolCallUid: keptText(o.Value("tool_call_uid")), Observed: flag(o, "observed", false), Once: textOf(o, "once_key"),
		Admission: textOf(o, "admission"), EffectDisposition: textOf(o, "effect_disposition")}
	// A row a backup kept out of the model context stays out: folded by a compaction when it says so, taken back otherwise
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
	// The fields the display metadata keeps are read as the store reads them back: the typed text of a withheld message and the category
	// are text, the reasoning tokens a whole number above 0, the excerpt mark true, and a list gives its texts (upstream withheld_prompt_text,
	// stamped_reasoning_tokens, is_unread_excerpt, lift_data_use)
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
	// A data use beside the display metadata goes into it over the one it holds, while the display metadata is an object or null (upstream
	// _message_row_params)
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

// contentOf returns the text and the media of a message content. Text is the text. A list of parts, the shape model APIs send, gives the
// text of its text parts on lines of their own and the media of its inline images, and every other part as its JSON. Any other value is
// its JSON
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

// inlineImage returns the image a part's image_url holds inline, as a data URL given as text or as the url of an object, and false for an
// image the part only links to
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

// jsonText returns a value as compact JSON, the way json.dumps writes it with the non-ASCII text kept, and empty text for a value it can't
// write
func jsonText(value any) string {
	data, err := jsonx.Dumps(value, jsonx.Style{Compact: true, Unicode: true})
	if err != nil {
		return ""
	}
	return string(data)
}

// toolCalls returns the tool calls a value names: a JSON list of calls, or the JSON text of one, as an import payload carries it. Each call
// is an object, or null for an empty call, with an id, and a function with a name and arguments, each text or null. A value of another
// shape, a call of another shape and a text that holds no such list name no calls, so the message is restored without them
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

// entries returns the entries of a JSON list, or of the JSON text of one, as text: an entry that is no text is empty text at its place.
// Nil for a value of another shape and for a text that holds no list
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

// listOrText returns the items of a list, or of the list the JSON text of a string holds, and false for any other value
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

// listTexts returns the texts of a list in order, nil for any other value
func listTexts(value any) []string {
	var out []string
	for _, item := range listOf(value) {
		if use, ok := item.(string); ok {
			out = append(out, use)
		}
	}
	return out
}

// listOf returns the items of a list, nil for any other value
func listOf(value any) []any {
	items, _ := value.([]any)
	return items
}

// objectOf returns an object, or the object the JSON text of a string holds, and nil for any other value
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

// bytesOf returns the bytes base64 text holds, as encoding/json writes bytes, and false for any other value
func bytesOf(value any) ([]byte, bool) {
	text, ok := value.(string)
	if !ok {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(text)
	return data, err == nil
}

// keptText returns a uid of a message, its message_uid or its tool_call_uid: the text, and no uid for a value that is no text, so the store
// gives the message a uid of its own and the result pairs with the call that names its id
func keptText(value any) string {
	text, _ := value.(string)
	return text
}

// textOf returns the text under the key: text as it is, a whole number as its digits, the form a column of text keeps an id given as a
// number in, and empty text for any other value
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

// whole returns an integer column as upstream's _import_int_or_bounded reads it: a value that int() reads inside the signed 64-bit range,
// and 0 for none, for a value int() can't read, and for one outside that range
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

// cost returns a float column as upstream's _import_float_or_finite reads it: a value that float() reads as a finite number, and 0, which
// the store keeps as no cost, for none, for a value float() can't read and for one that is no finite number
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

// billed reports whether a backup line holds a billed cost under the key: a value float() reads as a finite number, where upstream's
// _import_float_or_finite keeps a cost and stores none for every other value
func billed(o *jsonx.Object, key string) bool {
	value := o.Value(key)
	if value == nil {
		return false
	}
	f, err := jsonx.PyFloat(value)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// flag returns a flag as upstream's import reads one: on for a value that int() reads as anything but 0, and fallback for none and for a
// value int() can't read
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

// instant returns the time under the key when sessions.StoredInstant trusts it, and nil otherwise. The field and the session name an
// untrusted value in the warning StoredInstant logs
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

// unix returns the time of a count of Unix seconds, to the nearest nanosecond
func unix(seconds float64) time.Time {
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(math.Round(fraction*1e9)))
}

// uidList returns the uids of a list in their order, each once and none empty, so a merged message stands for each message it absorbed once
func uidList(uids []string) []string {
	var out []string
	for _, uid := range uids {
		if uid != "" && !slices.Contains(out, uid) {
			out = append(out, uid)
		}
	}
	return out
}
