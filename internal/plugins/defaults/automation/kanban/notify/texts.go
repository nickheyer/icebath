package notify

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Event kinds delivered to task subscribers; archived and unblocked events only advance the cursor silently.
var kinds = []string{board.EventCompleted, board.EventBlocked, board.EventGaveUp, board.EventCrashed, board.EventTimedOut, board.EventStatus,
	board.EventArchived, board.EventUnblocked, board.EventBlockLoop, board.EventReview, board.EventChanges}

// Event kinds included in session wake notifications, ordered for summary formatting.
var wakes = []string{board.EventCompleted, board.EventGaveUp, board.EventCrashed, board.EventTimedOut, board.EventBlocked, board.EventReview,
	board.EventChanges, board.EventBlockLoop}

// told holds a formatted notification line and optional handoff or review text for wake prompts.
type told struct {
	line string
	// Full handoff summary and redacted reviewer feedback.
	handoff, review string
}

// ping formats a notification line for a task event, returning false for silent event kinds.
func ping(slug string, task board.Task, event board.Event) (told, bool) {
	title, named := task.Title, head(slug, task)
	payload := event.Payload
	switch event.Kind {
	case board.EventCompleted:
		handoff := ""
		if summary := value(payload, "summary"); summary != nil {
			handoff = strings.TrimSpace(text(summary))
		} else if task.Result != "" {
			handoff = strings.TrimSpace(task.Result)
		}
		return told{line: "✔ " + named + " done: " + title + below(handoff), handoff: handoff}, true
	case board.EventReview:
		handoff := ""
		if summary := value(payload, "summary"); summary != nil {
			handoff = strings.TrimSpace(text(summary))
		}
		return told{line: "👀 " + named + " ready for review: " + title + below(handoff), handoff: handoff}, true
	case board.EventChanges:
		reason := cmp.Or(reviewed(payload["reason"]), "reviewer feedback requires changes")
		provenance := ""
		if reviewer := reviewed(payload["reviewer"]); reviewer != "" {
			provenance = ", reviewer @" + reviewer
		}
		if implementer := reviewed(payload["implementer"]); implementer != "" {
			provenance += " → implementer @" + implementer
		}
		return told{line: "🛑 " + tag(slug) + "Kanban " + task.ID + " review requested changes/BLOCK: " + reason + provenance,
			review: reason}, true
	case board.EventBlockLoop:
		why := "for orchestration attention"
		if kind, _ := payload["kind"].(string); kind == board.NeedsInput {
			why = "needs a human decision"
		}
		recurrences := filled(payload, "recurrences", " (blocked %sx for the same cause)")
		return told{line: "🛑 " + named + " routed to TRIAGE: " + why + recurrences + filled(payload, "reason", ": %s")}, true
	case board.EventGaveUp:
		count := "it kept failing"
		if times := value(payload, "failures"); times != nil {
			count = fmt.Sprintf("it failed %d times in a row", whole(times))
		}
		last := filled(payload, "error", " (last: %s)")
		return told{line: "⛔ " + named + " is now blocked: " + count + last + ". Fix the cause, then run /kanban unblock " + task.ID +
			" (or /kanban reassign " + task.ID + " <profile>). Log: /kanban log " + task.ID + "."}, true
	case board.EventTimedOut:
		span := "its time limit"
		if limit := value(payload, "limit_seconds"); limit != nil {
			span = fmt.Sprintf("its %d-minute limit", max(1, int(math.RoundToEven(float64(whole(limit))/60))))
		}
		return told{line: "⏱ " + named + " ran past " + span + " and was stopped. It will be retried automatically."}, true
	case board.EventBlocked:
		return told{line: "⏸ " + named + " blocked" + filled(payload, "reason", ": %s")}, true
	case board.EventCrashed:
		return told{line: "✖ " + named + ": its worker stopped unexpectedly. It will be retried automatically."}, true
	case board.EventStatus:
		return told{line: "🔄 " + named + " → " + text(value(payload, "status"))}, true
	}
	return told{}, false
}

// head formats the board tag, optional assignee handle, and task ID prefix for notification lines.
func head(slug string, task board.Task) string {
	given := ""
	if task.Assignee != "" {
		given = "@" + task.Assignee + " "
	}
	return tag(slug) + given + "Kanban " + task.ID
}

// tag formats the bracketed board slug prefix.
func tag(slug string) string {
	return "[" + slug + "] "
}

// below prepends a newline when text is non-empty.
func below(text string) string {
	if text == "" {
		return ""
	}
	return "\n" + text
}

// phrase maps a wake event kind to its status summary phrase.
func phrase(kind string) string {
	switch kind {
	case board.EventCompleted:
		return "completed"
	case board.EventGaveUp:
		return "gave up (retries exhausted)"
	case board.EventCrashed:
		return "crashed (worker exited), dispatcher will retry"
	case board.EventTimedOut:
		return "timed out, dispatcher will retry"
	case board.EventBlocked:
		return "blocked, needs attention"
	case board.EventReview:
		return "sent for review, the implementation is done"
	case board.EventChanges:
		return "review requested changes (BLOCK), implementation is not approved"
	case board.EventBlockLoop:
		return "routed to triage after repeated blocks, orchestration attention needed"
	}
	return "status changed"
}

// wake builds the prompt sent to a subscribed session when decision-worthy events occur, or empty if none match.
func wake(slug string, task board.Task, events []board.Event) string {
	seen := map[string]bool{}
	handoff, review := "", ""
	for _, event := range events {
		seen[event.Kind] = true
		said, ok := ping(slug, task, event)
		if !ok {
			continue
		}
		if said.handoff != "" {
			handoff = said.handoff
		}
		if said.review != "" {
			review = said.review
		}
	}
	var status []string
	for _, kind := range wakes {
		if seen[kind] {
			status = append(status, phrase(kind))
		}
	}
	if len(status) == 0 {
		return ""
	}
	assignee := "(unassigned)"
	if task.Assignee != "" {
		assignee = "@" + task.Assignee
	}
	out := "[kanban] Task " + task.ID + " " + strings.Join(status, ", ") + ".\nTitle: " + task.Title + "\nAssignee: " +
		assignee + "\nBoard: " + slug + "\n\nCheck the result or decide the next step."
	if handoff != "" {
		out += "\nResult: " + handoff
	}
	if review != "" {
		out += "\nReview feedback: " + review + "\nInspect the existing card and its current review run, and return work to the same " +
			"implementation task. Do not treat this BLOCK as approval and do not create a duplicate task."
	}
	return out + "\n\nThis is an automatic task-status notification, not a request to decompose the task again. Inspect the current board " +
		"before creating follow-up tasks. Do not recreate tasks or graphs that already exist."
}

// trouble reports whether event represents a transient or failure alert suppressed in quiet-warning chats.
func trouble(event board.Event) bool {
	switch event.Kind {
	case board.EventCrashed, board.EventTimedOut, board.EventGaveUp:
		return true
	case board.EventBlocked, board.EventBlockLoop:
		kind, _ := event.Payload["kind"].(string)
		return kind != board.NeedsInput
	case board.EventStatus:
		status, _ := event.Payload["status"].(string)
		return status == board.Blocked || status == board.Triage
	}
	return false
}

// Matches local filesystem paths in reviewer feedback for redaction.
var localPath = regexp.MustCompile(`/(?:Users|home|private|tmp|var|etc|workspace)/[^\s,;]+|[A-Za-z]:\\[^\s,;]+`)

// reviewed redacts secrets and replaces local filesystem paths with [local path] on a single line.
func reviewed(said any) string {
	words := redact.File(text(said), true)
	var out strings.Builder
	last := 0
	for _, at := range localPath.FindAllStringIndex(words, -1) {
		// Skip path-like substrings inside identifiers or URLs such as https://host/home/x.
		if before, _ := utf8.DecodeLastRuneInString(words[:at[0]]); at[0] > 0 && (before == '_' || before == ':' || before == '/' ||
			unicode.IsLetter(before) || unicode.IsDigit(before)) {
			continue
		}
		out.WriteString(words[last:at[0]])
		out.WriteString("[local path]")
		last = at[1]
	}
	out.WriteString(words[last:])
	return strs.Line(out.String())
}

// filled formats payload[key] using form, or returns empty if the key is unset or zero.
func filled(payload map[string]any, key, form string) string {
	given := value(payload, key)
	if given == nil {
		return ""
	}
	return fmt.Sprintf(form, text(given))
}

// value returns payload[key] if non-empty and non-zero, or nil otherwise.
func value(payload map[string]any, key string) any {
	switch v := payload[key].(type) {
	case bool:
		if v {
			return v
		}
	case float64:
		if v != 0 {
			return v
		}
	case string:
		if v != "" {
			return v
		}
	case []any:
		if len(v) > 0 {
			return v
		}
	case map[string]any:
		if len(v) > 0 {
			return v
		}
	}
	return nil
}

// text formats a payload value as a string, avoiding unnecessary decimal fractions on numbers.
func text(given any) string {
	switch v := given.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return fmt.Sprint(given)
}

// whole parses a payload value as an integer, returning 0 if not numeric.
func whole(given any) int {
	switch v := given.(type) {
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	}
	return 0
}
