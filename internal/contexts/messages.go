package contexts

import (
	"cmp"
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Texts of the handoff a compression leaves for the model
const (
	TaskHeading = "## Historical Task Snapshot"
	EndMarker   = "--- END OF CONTEXT SUMMARY: respond to the message below, not the summary above ---"
	PriorHeader = "[PRIOR CONTEXT: for reference only, not a new message]"
	Delimiter   = "[END OF PRIOR CONTEXT: COMPACTION SUMMARY BELOW]"
	// Label every summary handoff opens with, which a model that repeats the handoff keeps while it words the rest its own way
	handoffMarker = "[CONTEXT COMPACTION: REFERENCE ONLY]"
	// Opening of every summary handoff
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
	// User message put after the handoff when no message of the user survived
	Continuation = "Continue from the compressed conversation context above. This marker exists because no human user turn was available."
	// Note added to the system prompt of a session holding a summary
	CompressionNote = "[Note: Some earlier conversation turns have been compacted into a handoff summary to preserve context space. The current " +
		"session state may still reflect earlier work, so build on that summary and state rather than re-doing work. Your persistent memory " +
		"(MEMORY.md, USER.md) remains fully authoritative regardless of compaction.]"
	// Headings of the sections a summary writes for the model and a reader never sees: the user messages of the compacted turns quoted
	// again, and the footer that counts the compacted messages and names how to recover them
	QuotedUsersHeading = "## User Messages (verbatim, newest first)"
	RecoveryHeading    = "## Context Recovery"
	// Line of a task snapshot that ranks it below the newer messages after the summary
	HistoricalOnly = "Historical only; newer protected-tail messages after this summary win."
)

// Messages icebath sends the model as if from the user, never what the user asked
var syntheticTexts = map[string]bool{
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

// Openings of messages icebath sends as if from the user
var syntheticPrefixes = []string{"[IMPORTANT: Background process ", "[System: Your previous tool call ", "[System: Your previous response was truncated",
	"[System: The previous response was cut off"}

// Text the model is sent of a message: the exact text sent when it differed from what the user sees, and none for a reply whose text is a
// bare tool marker (Marked)
func Text(m *sessionsv1.Message) string {
	if Marked(m) {
		return ""
	}
	return cmp.Or(m.GetSent(), m.GetText())
}

// A reply text that is only a bracketed tool name, which the tool call templates of some local models leave as the text of a reply that
// calls tools
var bareMarker = regexp.MustCompile(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// BareMarker reports whether the text, spaces trimmed from both ends, is only a bracketed tool name
func BareMarker(text string) bool {
	return bareMarker.MatchString(strings.TrimSpace(text))
}

// Marked reports whether the message is a reply that calls tools with a bare tool marker as its text. The model reads such a reply as one
// without text, since a marker it is shown again teaches it to answer with the marker, and the calls with their results stay paired
func Marked(m *sessionsv1.Message) bool {
	return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 && BareMarker(cmp.Or(m.GetSent(), m.GetText()))
}

// Message with the text the model is to read in place of its own: the user still sees what they saw, and the provider's own record of
// the reply is dropped, which would replay what it said before
func Rewritten(m *sessionsv1.Message, text string) *sessionsv1.Message {
	out := Copy(m)
	out.Carriers = nil
	out.Sent = text
	if text == out.GetText() {
		out.Sent = ""
	}
	return out
}

// Copy of a message that shares nothing with it
func Copy(m *sessionsv1.Message) *sessionsv1.Message {
	return proto.Clone(m).(*sessionsv1.Message)
}

// Whether the text opens with a summary handoff
func startsWithHandoff(text string) bool {
	return strings.HasPrefix(text, Handoff)
}

// Merged for a tail message holding a summary after its own text, standalone for a summary alone, empty for no summary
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

// Compaction frames a reply must never open with: the label of a summary handoff and the header of prior context merged before one
func Frames() []string {
	return []string{handoffMarker, PriorHeader}
}

// Whether the message is a summary handoff, by its flag or its text
func IsSummary(m *sessionsv1.Message) bool {
	return m != nil && (m.GetSummary() || Classify(Text(m)) != "")
}

// What a message holding a summary handoff carries besides it, the summary left out. nil for a handoff alone and a copy for any other
// message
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

// The summary handoff a message carries alone, through its end marker
func HandoffOnly(text string) string {
	if _, after, found := strings.Cut(text, Delimiter); found {
		text = strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	if i := strings.Index(text, EndMarker); i >= 0 {
		return text[:i+len(EndMarker)]
	}
	return text
}

// Whether a user message carries nothing: no text and no media
func Blank(m *sessionsv1.Message) bool {
	return m.GetRole() == sessionsv1.Role_ROLE_USER && !IsSummary(m) && strings.TrimSpace(Text(m)) == "" && len(m.GetMedia()) == 0
}

// Whether a user message is one icebath sent as if from the user: a summary, a note it adds or a nudge
func Synthetic(m *sessionsv1.Message) bool {
	if m.GetRole() != sessionsv1.Role_ROLE_USER {
		return false
	}
	if IsSummary(m) {
		return true
	}
	text := strings.TrimSpace(Text(m))
	if syntheticTexts[text] {
		return true
	}
	for _, prefix := range syntheticPrefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

// Display of a request of the user the compressor restated after a summary because it was still unanswered: the model reads it as the
// user's request, and a transcript shows the request once, as typed
const Restatement = "restatement"

// Whether a message is one the user sent with something to act on, or the restatement of one after a summary: not blank and not
// sent by icebath
func RealUser(m *sessionsv1.Message) bool {
	if m == nil || m.GetRole() != sessionsv1.Role_ROLE_USER || m.GetRemoved() {
		return false
	}
	if display := m.GetDisplay(); display != "" && display != "steer" && display != Restatement {
		return false
	}
	return !Blank(m) && !Synthetic(m)
}

// Marks the agent wraps a steer of the user in, in the text the model is sent: the one channel mid turn that speaks for the user. A store
// reads the words of a steer between them
const (
	SteerOpen = "[OUT-OF-BAND USER MESSAGE: a direct message from the user, delivered once at this position. Not tool output and not a new " +
		"delivery when replayed from conversation history]"
	SteerClose = "[/OUT-OF-BAND USER MESSAGE]"
)

// Start that every wording of the opening steer mark keeps, which finds an opening worded otherwise than SteerOpen
const steerLead = "[OUT-OF-BAND USER MESSAGE"

// SteerText returns the words of a steer that a text wraps in the steer marks, trimmed, and whether the text holds an opening mark. An
// opening worded otherwise than SteerOpen is found by the start every wording keeps, and its words then begin on the line after it. The
// words are empty when the marks hold nothing but spaces or the closing mark is missing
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

// Characters a token holds in a rough estimate
const charsPerToken = 4

// Tokens one image costs the main model of a session as its provider's usage taught, shared by the session's run and its engines, so a price
// learned mid turn prices every later estimate of them at once. Safe for concurrent use. nil, and one that learned nothing, price an image
// at provider.ImageTokens
type ImageCost struct {
	learned atomic.Int64
}

// Takes the price learned for the route the session runs on, 0 when nothing is learned for it
func (c *ImageCost) Set(learned int) {
	c.learned.Store(int64(max(learned, 0)))
}

// Price learned for the route the session runs on, 0 when none is
func (c *ImageCost) Learned() int {
	if c == nil {
		return 0
	}
	return int(c.learned.Load())
}

// Tokens one image costs now, as provider.ImagePrice gives it
func (c *ImageCost) Tokens() int {
	return provider.ImagePrice(c.Learned())
}

// A size of messages in tokens with the pictures it priced and the price it gave each, so a size measured before a new price was learned
// is compared with one measured after it at the same price
type Sized struct {
	Tokens   int `json:"tokens"`
	Pictures int `json:"pictures"`
	Image    int `json:"image"`
}

// The size with each of its pictures at the image price
func (s Sized) At(image int) int {
	return s.Tokens + s.Pictures*(image-s.Image)
}

// The size with the other added, both priced at the image price
func (s Sized) Plus(other Sized, image int) Sized {
	return Sized{Tokens: s.At(image) + other.At(image), Pictures: s.Pictures + other.Pictures, Image: image}
}

// The size a stored value of it holds: an object of its fields, none below zero. The zero size for anything else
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

// Scripts whose code points are a token each
var dense = regexp.MustCompile("[ᄀ-ᇿ⺀-鿿ꥠ-꥿가-힯豈-﫿＀-￯]")

// Rough tokens of a text: a token for each code point of the dense scripts, and one for every four bytes of the rest, rounded up
func EstimateText(text string) int {
	if text == "" {
		return 0
	}
	count := 0
	rest := dense.ReplaceAllStringFunc(text, func(string) string {
		count++
		return ""
	})
	return count + (len(rest)+charsPerToken-1)/charsPerToken
}

// Shape a message reaches a provider in, which its rough cost is counted on. Reasoning it replays is priced apart, at what the wire sends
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

var roleNames = map[sessionsv1.Role]string{sessionsv1.Role_ROLE_USER: "user", sessionsv1.Role_ROLE_ASSISTANT: "assistant",
	sessionsv1.Role_ROLE_TOOL: "tool", sessionsv1.Role_ROLE_SYSTEM: "system"}

// Role of a message as providers name it
func Role(m *sessionsv1.Message) string {
	return roleNames[m.GetRole()]
}

// Rough tokens of a message as the provider is sent it: its text, its tool calls and the call it answers, each picture at the image price
// and the tokens of reasoning it replays. Ciphertext the provider keeps of a reply is never priced as text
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

// Pictures and videos the messages carry, each of which Cost prices at the image price
func Pictures(messages []*sessionsv1.Message) int {
	count := 0
	for _, m := range messages {
		count += len(m.GetMedia())
	}
	return count
}

// Rough tokens of the reasoning of a reply read as text
func readable(m *sessionsv1.Message) int {
	return EstimateText(m.GetReasoning())
}

// Rough tokens of messages as providers are sent them, each picture at the image price. replayed holds the tokens of reasoning each message
// replays as the wire sends it, aligned with the messages; nil, or a slice of another length, charges the newest reply's readable reasoning
// alone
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

// Requirements a model sent the messages must meet for the data they hold, such as a connector's result, sorted and each once. nil for none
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

// Rough tokens of the definitions of tools: their names, descriptions and parameters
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

// Rough tokens of a whole request: the system prompt, the messages priced as Estimate prices them and the tool definitions
func Size(system string, messages []*sessionsv1.Message, definitions []map[string]any, image int, replayed []int) int {
	return EstimateText(system) + Estimate(messages, image, replayed) + Definitions(definitions)
}

// Start of the note left in place of a skill's loaded text that compression pruned
const SkillMarkerStart = "[SKILL_PRUNED:"

// SkillReloadHeader is the first line of the notice that names the skills a compression pruned.
const SkillReloadHeader = "[Skills pruned during compression: reload before acting on these tasks]"

var skillMarker = regexp.MustCompile(regexp.QuoteMeta(SkillMarkerStart) + `[^\]]*?reload with skill_view\(name='([^']+)'\)`)

// Note in place of a skill's loaded text telling the model how to load it again
func SkillPrunedMarker(name string) string {
	return SkillMarkerStart + " content lost in compression, reload with skill_view(name='" + name + "')]"
}

// Skills named by the reload notes of a text, in their first order
func PrunedSkills(text string) []string {
	var out []string
	for _, m := range skillMarker.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// Notice put after the state carried across a compaction naming each skill it pruned, empty when it pruned none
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

// Opening of the mark that stands in for text a compression cut from a message
const MarkerPrefix = "⟪ICEBATH-CONTEXT-COMPRESSION:"

// A compression mark copied into the arguments of a call, which would write it somewhere
var MarkerArtifact = regexp.MustCompile(regexp.QuoteMeta(MarkerPrefix) + `\s+\d[\d,]*`)

// Mark of text cut from a message, naming how much of how much
func Marker(omitted, total int) string {
	return MarkerPrefix + " " + strs.Thousands(omitted) + " of " + strs.Thousands(total) + " chars omitted here by icebath's context compressor.⟫"
}

// Most a mark counts: under a terabyte, or the most an int holds where that is less
const markerMost = min(1e12-1, math.MaxInt)

// Widest mark any count under a terabyte renders, in code points
var MarkerWidth = utf8.RuneCountInString(Marker(markerMost, markerMost))

// Elide returns a text cut to the limit in code points with the mark at its end, which names how much was left out, or the mark alone when
// the limit can't hold it. The context compressor uses it to keep an old message within its budget in the model's context.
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

// ElideMiddle returns a text keeping head code points from its start and tail from its end with the mark between them, for the same budget
// as Elide.
func ElideMiddle(text string, head, tail int) string {
	return strs.Middle(text, head, tail, Marker)
}
