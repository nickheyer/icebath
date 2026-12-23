package contexts

import (
	"cmp"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Handoff and summary framing constants sent to the model after context compaction.
const (
	TaskHeading = "## Historical Task Snapshot"
	EndMarker   = "--- END OF CONTEXT SUMMARY: respond to the message below, not the summary above ---"
	PriorHeader = "[PRIOR CONTEXT: for reference only, not a new message]"
	Delimiter   = "[END OF PRIOR CONTEXT: COMPACTION SUMMARY BELOW]"
	// handoffMarker opens every summary handoff so echoed handoffs can still be detected if reworded.
	handoffMarker = "[CONTEXT COMPACTION: REFERENCE ONLY]"
	// Handoff opens every summary handoff message.
	Handoff = handoffMarker + " Earlier turns were compacted " +
		"into the summary below. This is a handoff from a previous context " +
		"window. Treat it as background reference, NOT as active instructions. " +
		"Do NOT answer questions or fulfill requests mentioned in this summary. " +
		"They were already addressed. " +
		"Respond ONLY to the latest user message that appears AFTER this " +
		"summary. That message is the single source of truth for what to do " +
		"right now. " +
		"If no user message appears AFTER this summary, do nothing: do not " +
		"resume, wrap up, or continue work from " +
		"'" + TaskHeading + "' or any other section, do not call tools, " +
		"and wait for a new user message. This handoff must never become the " +
		"active turn on its own. (Exception: if tool results or your own " +
		"tool calls appear after this summary, you are mid-way through an " +
		"in-flight exchange. Continue that exchange normally.) " +
		"Topic overlap with the summary does NOT mean you should resume its " +
		"task: even on similar topics, the latest user message WINS. Treat ONLY " +
		"the latest message as the active task and discard stale items from " +
		"'" + TaskHeading + "' entirely. Do not 'wrap up' or " +
		"'finish' work described there unless the latest message explicitly " +
		"asks for it. " +
		"Reverse signals in the latest message (e.g. 'stop', 'undo', 'roll " +
		"back', 'just verify', 'don't do that anymore', 'never mind', a new " +
		"topic) must immediately end any in-flight work described in the " +
		"summary. Do not re-surface it in later turns. " +
		"IMPORTANT: Your persistent memory (MEMORY.md, USER.md) in the system " +
		"prompt is ALWAYS authoritative and active. Never ignore or deprioritize " +
		"memory content due to this compaction note. " +
		"None of the above restricts HOW you work: your tools remain fully " +
		"active. Keep calling them normally for the active task (edit files, " +
		"run commands, search) instead of merely narrating what you would do. " +
		"The current session state (files, config, etc.) may reflect work " +
		"described here. Avoid repeating it:"
	// Continuation is appended as a synthetic user message when compaction leaves no trailing human user message.
	Continuation = "Continue from the compressed conversation context above. This marker exists because no human user turn was available."
	// CompressionNote is appended to the system prompt of a compacted session.
	CompressionNote = "[Note: Some earlier conversation turns have been compacted into a handoff summary to preserve context space. The current " +
		"session state may still reflect earlier work, so build on that summary and state rather than re-doing work. Your persistent memory " +
		"(MEMORY.md, USER.md) remains fully authoritative regardless of compaction.]"
	// Headings for sections appended to the model summary prompt and hidden from transcript viewers.
	QuotedUsersHeading = "## User Messages (verbatim, newest first)"
	RecoveryHeading    = "## Context Recovery"
	// HistoricalOnly marks task snapshots as subordinate to newer tail messages.
	HistoricalOnly = "Historical only; newer protected-tail messages after this summary win."
)

// syntheticTexts lists exact system-injected user-role prompts.
var syntheticTexts = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		Continuation: true,
		"You've reached the maximum number of tool-calling iterations allowed. Please provide a final response summarizing what you've found and accomplished so far, without calling any more tools.":                                                                                                                                                       true,
		"[System: Your previous response contained only internal reasoning and never produced a visible answer or tool call. Do not keep thinking. Produce your final answer as plain text now (or make the tool call you were planning).]":                                                                                                                  true,
		"[System: Continue now. Execute the required tool calls and only send your final answer after completing the task.]":                                                                                                                                                                                                                                 true,
		"[System: Your previous message ended the turn with a fragment that is not a usable answer. If the task is unfinished, continue it and then give the complete answer. If that fragment WAS your complete answer, send it again exactly as before.]":                                                                                                  true,
		"Your previous turn indicated a tool call but none was included. Do not narrate a plan or restate intent. Issue the actual tool call now to continue the task.":                                                                                                                                                                                      true,
		"You just executed tool calls but returned an empty response. Please process the tool results above and continue with the task.":                                                                                                                                                                                                                     true,
		"[System: The previous response was cut off by a network error mid-stream. This was a transport interruption, NOT a change in your capabilities. Your tools are still fully available. Call them as normal and ignore any earlier claim that you lack tool access. Continue the task from where you left off. Do not restart or repeat prior text.]": true,
		"[System: Your previous response was truncated by the output length limit. Continue exactly where you left off. Do not restart or repeat prior text. Finish the answer directly.]":                                                                                                                                                                   true,
	}
})

// syntheticPrefixes lists prefixes of system-injected user-role messages.
var syntheticPrefixes = []string{"[IMPORTANT: Background process ", "[System: Your previous tool call ", "[System: Your previous response was truncated",
	"[System: The previous response was cut off"}

// Text returns the model-facing text for m (Sent if overridden, otherwise Text), or "" if Marked.
func Text(m *sessionsv1.Message) string {
	if Marked(m) {
		return ""
	}
	return cmp.Or(m.GetSent(), m.GetText())
}

// bareMarker matches standalone bracketed tool markers emitted by some local tool-call templates.
var bareMarker = lazyRegexp(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// BareMarker reports whether trimmed text consists solely of a bracketed tool name.
func BareMarker(text string) bool {
	return bareMarker().MatchString(strings.TrimSpace(text))
}

// Marked reports whether m is a tool-calling assistant reply containing only a bare tool marker.
// Suppressing the marker prevents models from learning to echo it while keeping tool calls paired.
func Marked(m *sessionsv1.Message) bool {
	return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 && BareMarker(cmp.Or(m.GetSent(), m.GetText()))
}

// Rewritten returns a copy of m with model-facing text set to text while preserving the user-visible Text and clearing provider Carriers.
func Rewritten(m *sessionsv1.Message, text string) *sessionsv1.Message {
	out := Copy(m)
	out.Carriers = nil
	out.Sent = text
	if text == out.GetText() {
		out.Sent = ""
	}
	return out
}

// Copy returns a deep clone of m.
func Copy(m *sessionsv1.Message) *sessionsv1.Message {
	return proto.Clone(m).(*sessionsv1.Message)
}

// startsWithHandoff reports whether text begins with Handoff.
func startsWithHandoff(text string) bool {
	return strings.HasPrefix(text, Handoff)
}

// Classify returns "merged" for a tail message containing a handoff after Delimiter, "standalone" for a standalone handoff, or "".
func Classify(text string) string {
	text = strings.TrimLeftFunc(text, unicode.IsSpace)
	if _, after, found := strings.Cut(text, Delimiter); found {
		if startsWithHandoff(strings.TrimLeftFunc(after, unicode.IsSpace)) {
			return "merged"
		}
		return ""
	}
	if startsWithHandoff(text) {
		return "standalone"
	}
	return ""
}

// Frames returns the compaction frame prefixes forbidden at the start of assistant replies.
func Frames() []string {
	return []string{handoffMarker, PriorHeader}
}

// IsSummary reports whether m is a compaction summary message by flag or text framing.
func IsSummary(m *sessionsv1.Message) bool {
	return m != nil && (m.GetSummary() || Classify(Text(m)) != "")
}

// Unwrap extracts the original non-summary portion of m, returning nil for standalone handoffs or a clone for non-summaries.
func Unwrap(m *sessionsv1.Message) *sessionsv1.Message {
	if m == nil {
		return nil
	}
	if !IsSummary(m) {
		return Copy(m)
	}
	text := Text(m)
	prior := ""
	if before, _, found := strings.Cut(text, Delimiter); found {
		prior = strings.TrimSpace(before)
		if rest, ok := strings.CutPrefix(prior, PriorHeader); ok {
			prior = strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
	} else if _, after, found := strings.Cut(text, EndMarker); found {
		prior = strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	if prior == "" {
		return nil
	}
	out := Rewritten(m, prior)
	out.Summary, out.Absorbed = false, nil
	return out
}

// HandoffOnly returns just the summary handoff text through EndMarker, stripping any preceding merged context.
func HandoffOnly(text string) string {
	if _, after, found := strings.Cut(text, Delimiter); found {
		text = strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	if i := strings.Index(text, EndMarker); i >= 0 {
		return text[:i+len(EndMarker)]
	}
	return text
}

// Blank reports whether m is a non-summary user message with no text or media.
func Blank(m *sessionsv1.Message) bool {
	return m.GetRole() == sessionsv1.Role_ROLE_USER && !IsSummary(m) && strings.TrimSpace(Text(m)) == "" && len(m.GetMedia()) == 0
}

// Synthetic reports whether m is a system-injected user-role message (summary, nudge, or notice).
func Synthetic(m *sessionsv1.Message) bool {
	if m.GetRole() != sessionsv1.Role_ROLE_USER {
		return false
	}
	if IsSummary(m) {
		return true
	}
	text := strings.TrimSpace(Text(m))
	if syntheticTexts()[text] {
		return true
	}
	for _, prefix := range syntheticPrefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

// Restatement marks a user message restated after a summary handoff so transcripts render the original prompt once.
const Restatement = "restatement"

// RealUser reports whether m is a genuine non-empty user message (including steers and restatements).
func RealUser(m *sessionsv1.Message) bool {
	if m == nil || m.GetRole() != sessionsv1.Role_ROLE_USER || m.GetRemoved() {
		return false
	}
	if display := m.GetDisplay(); display != "" && display != "steer" && display != Restatement {
		return false
	}
	return !Blank(m) && !Synthetic(m)
}

// SteerOpen and SteerClose wrap mid-turn out-of-band user messages in model-facing text.
const (
	SteerOpen = "[OUT-OF-BAND USER MESSAGE: a direct message from the user, delivered once at this position. Not tool output and not a new " +
		"delivery when replayed from conversation history]"
	SteerClose = "[/OUT-OF-BAND USER MESSAGE]"
)

// steerLead matches the prefix shared across variants of the opening steer marker.
const steerLead = "[OUT-OF-BAND USER MESSAGE"

// SteerText extracts the trimmed steer message enclosed between steer markers and reports whether an opening marker was found.
func SteerText(text string) (string, bool) {
	start := strings.Index(text, SteerOpen)
	if start >= 0 {
		start += len(SteerOpen)
	} else {
		lead := strings.Index(text, steerLead)
		if lead < 0 {
			return "", false
		}
		start = lead + len(steerLead)
		if line := strings.IndexByte(text[lead:], '\n'); line >= 0 {
			start = lead + line + 1
		}
	}
	end := strings.Index(text[start:], SteerClose)
	if end < 0 {
		return "", true
	}
	return strings.TrimSpace(text[start : start+end]), true
}

// charsPerToken is the approximate ASCII byte-to-token ratio used by EstimateText.
const charsPerToken = 4

// ImageCost stores the dynamically learned per-image token cost for a session, defaulting to provider.ImageTokens when unset or nil.
type ImageCost struct {
	learned atomic.Int64
}

// Set updates the learned per-image token cost for the session's route.
func (c *ImageCost) Set(learned int) {
	c.learned.Store(int64(max(learned, 0)))
}

// Learned returns the learned per-image token cost, or 0 if unset or nil.
func (c *ImageCost) Learned() int {
	if c == nil {
		return 0
	}
	return int(c.learned.Load())
}

// Tokens returns the active per-image token price via provider.ImagePrice.
func (c *ImageCost) Tokens() int {
	return provider.ImagePrice(c.Learned())
}

// Sized records a token estimate along with the image count and unit image price used, enabling apples-to-apples comparison across price updates.
type Sized struct {
	Tokens   int `json:"tokens"`
	Pictures int `json:"pictures"`
	Image    int `json:"image"`
}

// At returns the token estimate re-priced at image tokens per picture.
func (s Sized) At(image int) int {
	return s.Tokens + s.Pictures*(image-s.Image)
}

// Plus returns the sum of s and other priced at image tokens per picture.
func (s Sized) Plus(other Sized, image int) Sized {
	return Sized{Tokens: s.At(image) + other.At(image), Pictures: s.Pictures + other.Pictures, Image: image}
}

// SizedOf decodes a Sized struct from a JSON-unmarshaled map, clamping negative values to 0.
func SizedOf(value any) Sized {
	fields, ok := value.(map[string]any)
	if !ok {
		return Sized{}
	}
	whole := func(key string) int {
		n, _ := fields[key].(float64)
		return max(int(n), 0)
	}
	return Sized{Tokens: whole("tokens"), Pictures: whole("pictures"), Image: whole("image")}
}

// dense matches CJK and Hangul characters counted as one token per code point.
var dense = lazyRegexp("[ᄀ-ᇿ⺀-鿿ꥠ-꥿가-힯豈-﫿＀-￯]")

// EstimateText estimates token count as 1 token per dense CJK/Hangul rune plus 1 token per 4 remaining bytes (rounded up).
func EstimateText(text string) int {
	if text == "" {
		return 0
	}
	count := 0
	rest := dense().ReplaceAllStringFunc(text, func(string) string {
		count++
		return ""
	})
	return count + (len(rest)+charsPerToken-1)/charsPerToken
}

// wire mirrors the provider-serialized message structure used for rough token estimation.
type wire struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []wireCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

var roleNames = sync.OnceValue(func() map[sessionsv1.Role]string {
	return map[sessionsv1.Role]string{sessionsv1.Role_ROLE_USER: "user", sessionsv1.Role_ROLE_ASSISTANT: "assistant",
		sessionsv1.Role_ROLE_TOOL: "tool", sessionsv1.Role_ROLE_SYSTEM: "system"}
})

// Role returns the wire role string for m.
func Role(m *sessionsv1.Message) string {
	return roleNames()[m.GetRole()]
}

// Cost estimates tokens for m including JSON-serialized role/text/tool calls, media attachments, and replayed reasoning tokens.
func Cost(m *sessionsv1.Message, image, replayed int) int {
	w := wire{Role: Role(m), Content: Text(m), ToolCallID: m.GetToolCallId(), Name: m.GetToolName()}
	for _, call := range m.GetToolCalls() {
		c := wireCall{ID: call.GetId(), Type: "function"}
		c.Function.Name, c.Function.Arguments = call.GetName(), call.GetArguments()
		w.ToolCalls = append(w.ToolCalls, c)
	}
	data, _ := json.Marshal(w)
	return EstimateText(string(data)) + max(image, 0)*len(m.GetMedia()) + max(replayed, 0)
}

// Pictures returns the total number of media attachments across messages.
func Pictures(messages []*sessionsv1.Message) int {
	count := 0
	for _, m := range messages {
		count += len(m.GetMedia())
	}
	return count
}

// readable estimates tokens for an assistant message's plaintext reasoning.
func readable(m *sessionsv1.Message) int {
	return EstimateText(m.GetReasoning())
}

// Estimate sums Cost over messages using image tokens per attachment and aligned replayed reasoning counts (or the newest reply's readable reasoning when replayed is nil).
func Estimate(messages []*sessionsv1.Message, image int, replayed []int) int {
	if len(replayed) != len(messages) {
		replayed = nil
	}
	newest := -1
	if replayed == nil {
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				newest = i
				break
			}
		}
	}
	total := 0
	for i, m := range messages {
		spent := 0
		switch {
		case replayed != nil:
			spent = replayed[i]
		case i == newest:
			spent = readable(m)
		}
		total += Cost(m, image, spent)
	}
	return total
}

// DataUse returns the sorted, deduplicated data-use requirements across messages.
func DataUse(messages []*sessionsv1.Message) []string {
	var out []string
	for _, m := range messages {
		for _, use := range m.GetDataUse() {
			if use = strings.TrimSpace(use); use != "" {
				out = append(out, use)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Definitions estimates tokens for tool names, descriptions, and JSON parameter schemas.
func Definitions(definitions []map[string]any) int {
	chars := 0
	for _, definition := range definitions {
		source := definition
		if function, ok := definition["function"].(map[string]any); ok {
			source = function
		}
		for _, field := range []string{"name", "description"} {
			if text, ok := source[field].(string); ok {
				chars += utf8.RuneCountInString(text)
			}
		}
		parameters := source["parameters"]
		if parameters == nil {
			parameters = map[string]any{}
		}
		data, _ := json.Marshal(parameters)
		chars += utf8.RuneCountInString(string(data))
	}
	return (chars + 3) / 4
}

// Size estimates total request tokens across system prompt, messages, and tool definitions.
func Size(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) int {
	return EstimateText(system) + Estimate(messages, image, replayed) + Definitions(definitions)
}

// SkillMarkerStart prefixes placeholder notices left when a skill definition is pruned during compaction.
const SkillMarkerStart = "[SKILL_PRUNED:"

// SkillReloadHeader is the first line of the notice listing skills pruned during compaction.
const SkillReloadHeader = "[Skills pruned during compression: reload before acting on these tasks]"

var skillMarker = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(SkillMarkerStart) + `[^\]]*?reload with skill_view\(name='([^']+)'\)`)
})

// SkillPrunedMarker returns the placeholder instructing the model how to reload pruned skill name.
func SkillPrunedMarker(name string) string {
	return SkillMarkerStart + " content lost in compression, reload with skill_view(name='" + name + "')]"
}

// PrunedSkills extracts unique skill names referenced by skill-pruned markers in text, in first-seen order.
func PrunedSkills(text string) []string {
	var out []string
	for _, m := range skillMarker().FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// SkillReloadNotice builds a reload reminder for any skills pruned from messages, or "" if none were pruned.
func SkillReloadNotice(messages []*sessionsv1.Message) string {
	var pruned []string
	for _, m := range messages {
		pruned = append(pruned, PrunedSkills(Text(m))...)
	}
	names := strs.Unique(pruned)
	if len(names) == 0 {
		return ""
	}
	calls := make([]string, 0, len(names))
	for _, name := range names {
		calls = append(calls, "skill_view(name='"+name+"')")
	}
	return SkillReloadHeader + "\n" +
		"The task list above crossed the compression boundary verbatim, but the skill instructions that governed it were pruned. Before " +
		"executing any preserved task that depends on these skills, reload them first: " + strings.Join(calls, "; ") + ". After reloading, " +
		"re-check that each pending task is still justified. Findings recorded before the boundary may have invalidated it."
}

// MarkerPrefix opens truncation markers inserted by the context compressor.
const MarkerPrefix = "⟪ICEBATH-CONTEXT-COMPRESSION:"

// MarkerArtifact matches compression marker prefixes echoed inside tool-call arguments.
var MarkerArtifact = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(regexp.QuoteMeta(MarkerPrefix) + `\s+\d[\d,]*`) })

// Marker formats an omission marker reporting how many of total characters were removed.
func Marker(omitted, total int) string {
	return MarkerPrefix + " " + strs.Thousands(omitted) + " of " + strs.Thousands(total) + " chars omitted here by icebath's context compressor.⟫"
}

// markerMost is the upper bound used to compute MarkerWidth.
const markerMost = min(1e12-1, math.MaxInt)

// MarkerWidth is the maximum rune width of Marker for counts under 1e12.
var MarkerWidth = sync.OnceValue(func() int { return utf8.RuneCountInString(Marker(markerMost, markerMost)) })

// Elide truncates text to at most limit code points, appending Marker (or returning only Marker if limit is too small).
func Elide(text string, limit int) string {
	total := utf8.RuneCountInString(text)
	if total <= limit {
		return text
	}
	head := limit - utf8.RuneCountInString(Marker(total, total))
	if head <= 0 {
		return Marker(total, total)
	}
	kept := strings.TrimRightFunc(strs.Head(text, head), unicode.IsSpace)
	return kept + Marker(total-utf8.RuneCountInString(kept), total)
}

// ElideMiddle truncates the middle of text, keeping head and tail code points separated by Marker.
func ElideMiddle(text string, head, tail int) string {
	return strs.Middle(text, head, tail, Marker)
}
