package contexts

import (
	"cmp"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a high-risk confirmation the user typed stays one the model may act on
const ConfirmationExpiry = 60 * time.Second

// Answers on replay for a call whose run was stopped or that has no result, by whether its tool may change something
const (
	interruptedChanging = "[Orphan recovery: interrupted side-effecting tool may have executed; its effect is UNKNOWN. Inspect state before retrying.]"
	interruptedReading  = "[Orphan recovery: interrupted read-only tool did not complete.]"
	danglingChanging    = "[Orphan recovery: this tool may have executed before icebath stopped; its effect is UNKNOWN. Inspect current state " +
		"before retrying.]"
	danglingReading = "[Orphan recovery: this read-only tool did not complete and had no effect.]"
)

const expiredConfirmation = "[A high-risk confirmation previously given here has EXPIRED and must not be acted on. Ask the user to re-confirm " +
	"explicitly before performing any destructive action.]"

var confirmationPhrases = []string{"confirm forced restart", "confirm forced reboot", "confirm shutdown", "confirm reboot", "confirm power off",
	"yes, delete everything", "confirm wipe", "confirm factory reset", "確認強制重開機", "確認強制重開", "確認重啟"}

// The group holds what follows the word, whose first character must not continue it
var interruptMarker = regexp.MustCompile(`(?i)^\[(?:command|execution) interrupted([^\n]*)\]$`)

// A JSON result can only hold the marker in its output with the word written out or escaped, so one with neither is not decoded
var interruptWord = regexp.MustCompile(`(?i)interrupted|\\u`)

// Interrupted reports whether a tool result is the output of a stopped run: the marker ends a bare text, or the output of a JSON result whose
// exit code is not 0
func Interrupted(content string) bool {
	output := content
	if strings.HasPrefix(strings.TrimLeftFunc(content, strs.Space), "{") {
		if !interruptWord.MatchString(content) {
			return false
		}
		decoder := json.NewDecoder(strings.NewReader(content))
		decoder.UseNumber()
		var envelope map[string]any
		if decoder.Decode(&envelope) != nil || decoder.Decode(new(any)) != io.EOF || zeroExit(envelope["exit_code"]) {
			return false
		}
		text, ok := envelope["output"].(string)
		if !ok {
			return false
		}
		output = text
	}
	output = strings.TrimRightFunc(output, strs.Space)
	output = output[strings.LastIndexByte(output, '\n')+1:]
	match := interruptMarker.FindStringSubmatch(output)
	if match == nil {
		return false
	}
	next, _ := utf8.DecodeRuneInString(match[1])
	return match[1] == "" || !unicode.IsLetter(next) && !unicode.IsNumber(next) && next != '_'
}

// Missing, null, false and every number equal to 0 count as an exit code of 0
func zeroExit(code any) bool {
	switch code := code.(type) {
	case nil:
		return true
	case bool:
		return !code
	case json.Number:
		n, _ := code.Float64()
		return n == 0
	}
	return false
}

// Canonical is the history replayed to a model, the same for one now on every request and resume; a zero now reads the clock. The input is
// never changed, and comes back itself when nothing changed
func Canonical(history []*sessionsv1.Message, effect func(tool string) tools.Effect, now time.Time) []*sessionsv1.Message {
	if len(history) == 0 {
		return history
	}
	if now.IsZero() {
		now = time.Now()
	}
	changing := func(tool string) bool {
		return tool == "" || effect == nil || effect(tool) != tools.ReadOnly
	}
	return expireConfirmations(answerDangling(stripInterrupted(history, changing), changing), now)
}

func stripInterrupted(history []*sessionsv1.Message, changing func(string) bool) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, 0, len(history))
	changed := false
	for i := 0; i < len(history); {
		m := history[i]
		if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) > 0 {
			j := i + 1
			for j < len(history) && history[j].GetRole() == sessionsv1.Role_ROLE_TOOL {
				j++
			}
			block := history[i+1 : j]
			if slices.ContainsFunc(block, stopped) {
				changed = true
				calls := m.GetToolCalls()
				// A block of read-only calls goes whole
				if slices.ContainsFunc(calls, func(call *sessionsv1.ToolCall) bool { return changing(call.GetName()) }) {
					out = append(out, m)
					for _, result := range block {
						if stopped(result) {
							disposition, notice := orphanRecovery(answeredTool(calls, result), changing, interruptedChanging, interruptedReading)
							result = recoveredResult(result, notice, disposition)
						}
						out = append(out, result)
					}
				}
				i = j
				continue
			}
		}
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL && stopped(m) {
			changed = true
		} else {
			out = append(out, m)
		}
		i++
	}
	if !changed {
		return history
	}
	return out
}

// A trailing reply answered in part is left to resume
func answerDangling(history []*sessionsv1.Message, changing func(string) bool) []*sessionsv1.Message {
	n := len(history)
	if n == 0 {
		return history
	}
	last := history[n-1]
	calls := last.GetToolCalls()
	if last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || len(calls) == 0 {
		return history
	}
	if !slices.ContainsFunc(calls, func(call *sessionsv1.ToolCall) bool { return changing(call.GetName()) }) {
		return history[: n-1 : n-1]
	}
	out := make([]*sessionsv1.Message, n, n+len(calls))
	copy(out, history)
	for _, call := range calls {
		name := cmp.Or(call.GetName(), "unknown")
		disposition, notice := orphanRecovery(name, changing, danglingChanging, danglingReading)
		out = append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolCallUid: call.GetUid(), ToolName: name,
			Text: notice, Failed: true, EffectDisposition: disposition})
	}
	return out
}

// A stamp that can't be read or lies after now expires, and a message with no stamp is left alone
func expireConfirmations(history []*sessionsv1.Message, now time.Time) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for i, m := range history {
		if m.GetRole() != sessionsv1.Role_ROLE_USER || m.GetTime() == nil || !dangerousConfirmation(m.GetText()) {
			continue
		}
		if at := m.GetTime(); at.IsValid() {
			if age := now.Sub(at.AsTime()); age >= 0 && age <= ConfirmationExpiry {
				continue
			}
		}
		if out == nil {
			out = slices.Clone(history)
		}
		redacted := Copy(m)
		redacted.Text, redacted.Sent, redacted.Shown, redacted.Carriers, redacted.Attachments = expiredConfirmation, "", "", nil, nil
		out[i] = redacted
	}
	if out == nil {
		return history
	}
	return out
}

func dangerousConfirmation(text string) bool {
	lowered := strings.ToLower(text)
	return slices.ContainsFunc(confirmationPhrases, func(phrase string) bool { return strings.Contains(lowered, phrase) })
}

func stopped(m *sessionsv1.Message) bool {
	return Interrupted(Text(m))
}

func orphanRecovery(tool string, changing func(string) bool, mayChange, readOnly string) (string, string) {
	if changing(tool) {
		return "unknown", mayChange
	}
	return "none", readOnly
}

// The tool of the last call the result answers, by uid where both have one and by id otherwise. Empty for a result that answers none of
// them, whose tool counts as one that may have changed something, as nothing tells which call it was
func answeredTool(calls []*sessionsv1.ToolCall, result *sessionsv1.Message) string {
	for _, call := range slices.Backward(calls) {
		if uid := result.GetToolCallUid(); uid != "" && call.GetUid() != "" {
			if uid == call.GetUid() {
				return call.GetName()
			}
			continue
		}
		if id := result.GetToolCallId(); id != "" && id == call.GetId() {
			return call.GetName()
		}
	}
	return ""
}

func recoveredResult(m *sessionsv1.Message, notice, disposition string) *sessionsv1.Message {
	out := Copy(m)
	out.Text, out.Sent, out.Shown, out.EffectDisposition, out.Failed = notice, "", "", disposition, true
	out.Media, out.Carriers, out.Injections, out.DataUse, out.UnreadExcerpt = nil, nil, nil, nil, false
	out.Truncated, out.ContentBytes, out.ContentChars = false, 0, 0
	return out
}
