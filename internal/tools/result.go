package tools

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Result reads what message, a stored tool result, holds: whether it came from an outside source, whether it repeats an earlier
// result, why it failed, the files it names, its structured value and the text after it, and the typed parts of its kind (diff lines,
// content blocks, a delegation). It works from the message's text and display alone, so a client gets the same from the server
// whether the message is live or read from history. It returns nil for a message that is not a tool result.
func (r *Registry) Result(message *sessionsv1.Message) *toolsv1.ToolResult {
	if message.GetRole() != sessionsv1.Role_ROLE_TOOL {
		return nil
	}
	def, known := r.Def(message.GetToolName())
	out := &toolsv1.ToolResult{}
	if known {
		out.Kind = ViewKindProto(def.EffectiveViewKind())
	}
	whole := message.GetText()
	body := Unwrapped(whole)
	out.Outside = body != whole
	if first, spilled, ok := Repeat(body); ok {
		out.Repeats = first
		if spilled != "" {
			out.Saved = append(out.Saved, &toolsv1.SavedFile{Path: spilled, Kind: toolsv1.SavedKind_SAVED_KIND_REPEATED})
		}
		return out
	}
	readable := body
	if path, chars, preview, ok := spilledOf(body); ok {
		out.Saved = append(out.Saved, &toolsv1.SavedFile{Path: path, Kind: toolsv1.SavedKind_SAVED_KIND_OUTPUT, Chars: chars, Preview: preview})
		readable = preview
	}
	value, raw, rest, isJSON := leading(readable)
	if isJSON {
		if data, err := structpb.NewValue(value); err == nil {
			out.Data = data
		}
		out.Notes = strings.TrimSpace(rest)
		readable = raw
		if known && def.Returns != nil {
			out.Saved = append(out.Saved, declaredFiles(def.Returns, value)...)
		}
	}
	if message.GetFailed() {
		out.Error = failureOf(message.GetShown(), value, readable)
	}
	switch out.Kind {
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF:
		out.Diff = DiffLines(message.GetShown())
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS:
		blocks, content, failed := contentOf(message.GetShown())
		out.Blocks, out.Structured = blocks, content
		out.Saved = append(out.Saved, blockFiles(blocks)...)
		if failed && message.GetFailed() && out.Error == "" {
			out.Error = blockError(blocks)
		}
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_DELEGATION:
		if object, ok := value.(map[string]any); ok {
			out.Delegation = delegationOf(object)
		}
	}
	if readable != whole {
		out.Text = readable
	}
	return out
}

// spilledOf reads a spilled-output block: the file holding the whole output, its size in characters, and the preview it shows.
func spilledOf(result string) (path string, chars int64, preview string, ok bool) {
	path, _, preview, ok = Saved(result)
	if !ok {
		return "", 0, "", false
	}
	for line := range strings.SplitSeq(result, "\n") {
		if sized, found := strings.CutPrefix(line, spillSizeLead); found {
			count, _, _ := strings.Cut(sized, " characters")
			chars, _ = strconv.ParseInt(strings.ReplaceAll(count, ",", ""), 10, 64)
			break
		}
	}
	return path, chars, preview, true
}

// leading decodes the JSON object or array text starts with, and returns it with the text of the value and the text after it. It
// reports false when text does not start with a whole JSON object or array.
func leading(text string) (value any, raw, rest string, ok bool) {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if !structured(trimmed) {
		return nil, "", "", false
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	if decoder.Decode(&value) != nil {
		return nil, "", "", false
	}
	end := decoder.InputOffset()
	return value, trimmed[:end], trimmed[end:], true
}

// structured reports whether text begins with a JSON object or array.
func structured(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && (text[0] == '{' || text[0] == '[')
}

// failureOf returns the words a failed result gives for its failure: the display text when it is plain words, else the error or the
// message of the result's JSON value, else the readable text of the result when it is not JSON.
func failureOf(shown string, value any, readable string) string {
	if display := strings.TrimSpace(shown); display != "" && !structured(display) && !strings.HasPrefix(display, "data:") {
		return display
	}
	if object, ok := value.(map[string]any); ok {
		for _, key := range []string{"error", "message"} {
			if words := worded(object[key]); words != "" {
				return words
			}
		}
	}
	if words := strings.TrimSpace(readable); !structured(words) {
		return words
	}
	return ""
}

// worded returns readable words from a decoded JSON error value: a string itself, the first worded field of an object, or its scalar
// fields as "Label value" pairs, and the words of each item of a list on lines of their own.
func worded(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		for _, name := range []string{"message", "detail", "error", "reason", "description", "title"} {
			if words := worded(v[name]); words != "" {
				return words
			}
		}
		var parts []string
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if words, ok := scalar(v[key]); ok && words != "" {
				parts = append(parts, keyWords(key)+" "+words)
			}
		}
		return strings.Join(parts, ", ")
	case []any:
		var parts []string
		for _, item := range v {
			if words := worded(item); words != "" {
				parts = append(parts, words)
			}
		}
		return strings.Join(parts, "\n")
	}
	words, _ := scalar(value)
	return words
}

// scalar returns a decoded JSON scalar in words, reporting false for an object or a list.
func scalar(value any) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "", true
	case string:
		return v, true
	case bool:
		if v {
			return "yes", true
		}
		return "no", true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// keyWords turns a JSON key such as "retryAfter" or "status_code" into words such as "Retry after" or "Status code".
func keyWords(key string) string {
	var words []string
	var word []rune
	runes := []rune(key)
	flush := func() {
		if len(word) > 0 {
			words = append(words, string(word))
			word = nil
		}
	}
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == ' ' || r == '.':
			flush()
		case unicode.IsUpper(r) && i > 0 && (unicode.IsLower(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1]) &&
			unicode.IsUpper(runes[i-1])):
			flush()
			word = append(word, r)
		default:
			word = append(word, r)
		}
	}
	flush()
	for i, w := range words {
		if lower := strings.ToLower(w); lower != w && strings.ToUpper(w) != w {
			words[i] = lower
		}
	}
	if len(words) == 0 {
		return key
	}
	return strs.Capital(strings.Join(words, " "))
}

// DiffLines returns the lines of the unified diff text, each with its kind (diff.Kinds), or nil when text holds no hunk.
func DiffLines(text string) []*toolsv1.DiffLine {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !slices.ContainsFunc(diff.Parse(text), func(file diff.File) bool { return len(file.Hunks) > 0 }) {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	kinds := diff.Kinds(lines)
	out := make([]*toolsv1.DiffLine, len(lines))
	for i, line := range lines {
		out[i] = &toolsv1.DiffLine{Kind: diffKind(kinds[i]), Text: line}
	}
	return out
}

// diffKind maps a diff.Kind to its wire DiffLineKind.
func diffKind(kind diff.Kind) toolsv1.DiffLineKind {
	switch kind {
	case diff.Header:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_HEADER
	case diff.Head:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_HUNK
	case diff.Context:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_CONTEXT
	case diff.Added:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_ADDED
	case diff.Removed:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_REMOVED
	case diff.Note:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_NOTE
	default:
		return toolsv1.DiffLineKind_DIFF_LINE_KIND_UNSPECIFIED
	}
}

// shownResult is the MCP CallToolResult JSON object a content-blocks result keeps in its display: full text, image thumbnails,
// resource URIs and text without raw data, and the structured content.
type shownResult struct {
	Content []struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Data        string `json:"data"`
		MimeType    string `json:"mimeType"`
		URI         string `json:"uri"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Size        int64  `json:"size"`
		Resource    *struct {
			URI      string `json:"uri"`
			MimeType string `json:"mimeType"`
			Text     string `json:"text"`
			Blob     string `json:"blob"`
		} `json:"resource"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// contentOf reads the content blocks and the structured content of the MCP CallToolResult JSON object a content-blocks result keeps
// in its display, and whether that result reports an error. It returns nothing for a display that holds no such object.
func contentOf(shown string) ([]*toolsv1.ContentBlock, *structpb.Value, bool) {
	var result shownResult
	if !structured(shown) || json.Unmarshal([]byte(strings.TrimSpace(shown)), &result) != nil {
		return nil, nil, false
	}
	blocks := make([]*toolsv1.ContentBlock, 0, len(result.Content))
	for _, block := range result.Content {
		typed := &toolsv1.ContentBlock{Type: block.Type, Text: block.Text, MimeType: block.MimeType, Uri: block.URI, Name: block.Name,
			Description: block.Description, Size: block.Size, Data: decoded(block.Data)}
		if res := block.Resource; res != nil {
			typed.Resource = &toolsv1.EmbeddedResource{Uri: res.URI, MimeType: res.MimeType, Text: res.Text, Thumbnail: decoded(res.Blob)}
		}
		blocks = append(blocks, typed)
	}
	var content *structpb.Value
	if raw := strings.TrimSpace(string(result.StructuredContent)); raw != "" && raw != "null" {
		var value any
		if json.Unmarshal(result.StructuredContent, &value) == nil {
			content, _ = structpb.NewValue(value)
		}
	}
	return blocks, content, result.IsError
}

// decoded returns the bytes of base64 data, ignoring the line breaks and spaces some servers put in it, or nil when it is not base64.
func decoded(data string) []byte {
	if data == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.Map(func(r rune) rune {
		if strings.ContainsRune("\r\n\t ", r) {
			return -1
		}
		return r
	}, data))
	if err != nil {
		return nil
	}
	return raw
}

// blockFiles lists the files icebath saved the image and audio blocks in, which those blocks point to with a file URI, each with the
// field that names it. The URI of a resource or a resource link is the tool's own name for it, never a file icebath saved, so it is
// left out: a server could otherwise point a client's read at any file of the folders ToolService.Saved reads.
func blockFiles(blocks []*toolsv1.ContentBlock) []*toolsv1.SavedFile {
	var files []*toolsv1.SavedFile
	for i, block := range blocks {
		if kind := block.GetType(); kind != "image" && kind != "audio" {
			continue
		}
		if path, ok := strings.CutPrefix(block.GetUri(), "file://"); ok && strings.TrimSpace(path) != "" {
			files = append(files, &toolsv1.SavedFile{Path: path, Kind: toolsv1.SavedKind_SAVED_KIND_MEDIA,
				Field: "blocks." + strconv.Itoa(i) + ".uri"})
		}
	}
	return files
}

// blockError returns the text of the text blocks of a content-blocks result that reports an error, one block a line.
func blockError(blocks []*toolsv1.ContentBlock) string {
	var lines []string
	for _, block := range blocks {
		if words := strings.TrimSpace(block.GetText()); words != "" && cmp.Or(block.GetType(), "text") == "text" {
			lines = append(lines, words)
		}
	}
	return strings.Join(lines, "\n")
}

// delegationOf reads the result object of a delegation (ToolViewKind DELEGATION): the tasks it ran, the background delegation it
// dispatched, or the action it took on running subagents.
func delegationOf(object map[string]any) *toolsv1.Delegation {
	d := &toolsv1.Delegation{Action: jsonText(object["action"]), Status: jsonText(object["status"]),
		Note: cmp.Or(jsonText(object["note"]), jsonText(object["message"])), TotalSeconds: jsonNumber(object["total_duration_seconds"]),
		DelegationId: jsonText(object["delegation_id"]), SubagentId: jsonText(object["subagent_id"])}
	results, _ := object["results"].([]any)
	for _, item := range results {
		task, ok := item.(map[string]any)
		if !ok {
			continue
		}
		d.Tasks = append(d.Tasks, &toolsv1.DelegatedTask{Index: int32(jsonNumber(task["task_index"])), Status: jsonText(task["status"]),
			Summary: jsonText(task["summary"]), Error: jsonText(task["error"]), Seconds: jsonNumber(task["duration_seconds"]),
			Model: jsonText(task["model"]), ApiCalls: int32(jsonNumber(task["api_calls"])), ExitReason: jsonText(task["exit_reason"]),
			SummaryPath: jsonText(task["summary_full_path"])})
	}
	subagents, _ := object["subagents"].([]any)
	for _, item := range subagents {
		subagent, ok := item.(map[string]any)
		if !ok {
			continue
		}
		accepting, _ := subagent["accepting_steer"].(bool)
		d.Subagents = append(d.Subagents, &toolsv1.Subagent{Id: jsonText(subagent["subagent_id"]), ParentId: jsonText(subagent["parent_id"]),
			Goal: jsonText(subagent["goal"]), Model: jsonText(subagent["model"]), Status: jsonText(subagent["status"]),
			RunningSeconds: jsonNumber(subagent["running_seconds"]), AcceptingSteer: accepting, Note: jsonText(subagent["note"])})
	}
	goals, _ := object["goals"].([]any)
	for _, goal := range goals {
		if words := jsonText(goal); words != "" {
			d.Goals = append(d.Goals, words)
		}
	}
	return d
}

// jsonText returns a decoded JSON string, or the words of a number or a boolean, or empty for null, an object or a list.
func jsonText(value any) string {
	switch value.(type) {
	case string, float64, bool:
		words, _ := scalar(value)
		return words
	}
	return ""
}

// jsonNumber returns a decoded JSON number, or 0 for anything else.
func jsonNumber(value any) float64 {
	n, _ := value.(float64)
	return n
}

// BoundedResult returns result as a live event carries it: within limit bytes it is returned as it is, and above it a copy keeps what
// a client needs to place it (kind, outside, repeats, error, the saved files without their previews, the delegation without its task
// summaries) and sets cut, so a client reads the rest with SessionService.Expand.
func BoundedResult(result *toolsv1.ToolResult, limit int) *toolsv1.ToolResult {
	if result == nil || proto.Size(result) <= limit {
		return result
	}
	cut := proto.CloneOf(result)
	cut.Text, cut.Data, cut.Notes, cut.Diff, cut.Blocks, cut.Structured, cut.Cut = "", nil, "", nil, nil, nil, true
	for _, saved := range cut.GetSaved() {
		saved.Preview = ""
	}
	for _, task := range cut.GetDelegation().GetTasks() {
		task.Summary = ""
	}
	if len(cut.GetError()) > limit/2 {
		cut.Error = strs.Clip(cut.GetError(), limit/8)
	}
	return cut
}
