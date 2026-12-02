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

// Kinds of event a follow is told of; archived and unblocked ones are taken in silence
var kinds = []string{board.EventCompleted, board.EventBlocked, board.EventGaveUp, board.EventCrashed, board.EventTimedOut, board.EventStatus,
	board.EventArchived, board.EventUnblocked, board.EventBlockLoop, board.EventReview, board.EventChanges}

// Kinds of event that hand a decision back to the session that follows a task, in the order its wake tells them
var wakes = []string{board.EventCompleted, board.EventGaveUp, board.EventCrashed, board.EventTimedOut, board.EventBlocked, board.EventReview,
	board.EventChanges, board.EventBlockLoop}

// What a ping says of one event: its line, and what a wake of the session that follows the task carries of it, empty for nothing
type told struct {
	line string
	// First line of the handoff, and the words of the reviewer who asked for changes
	handoff, review string
}

// What a follow is pinged with for the event of the task on the board; false for a kind it is told of in silence
func ping(slug string, task board.Task, event board.Event) (told, bool) {
	title, named := strs.Head(task.Title, 120), head(slug, task)
	payload := event.Payload
	switch event.Kind {
	case board.EventCompleted:
		handoff := ""
		if summary := value(payload, "summary"); summary != nil {
			handoff = firstLine(text(summary), 200)
		} else if task.Result != "" {
			handoff = firstLine(task.Result, 160)
		}
		return told{line: "✔ " + named + " done — " + title + below(handoff), handoff: handoff}, true
	case board.EventReview:
		shown, handoff := "", ""
		if summary := value(payload, "summary"); summary != nil {
			shown, handoff = strs.Head(text(summary), 200), firstLine(text(summary), 200)
		}
		return told{line: "👀 " + named + " ready for review — " + title + below(shown), handoff: handoff}, true
	case board.EventChanges:
		reason := cmp.Or(reviewed(payload["reason"], 160), "reviewer feedback requires changes")
		provenance := ""
		if reviewer := reviewed(payload["reviewer"], 48); reviewer != "" {
			provenance = " — reviewer @" + reviewer
		}
		if implementer := reviewed(payload["implementer"], 48); implementer != "" {
			provenance += " → implementer @" + implementer
		}
		return told{line: "🛑 " + tag(slug) + "Kanban " + task.ID + " review requested changes/BLOCK: " + reason + provenance,
			review: reason}, true
	case board.EventBlockLoop:
		why := "for orchestration attention"
		if kind, _ := payload["kind"].(string); kind == board.NeedsInput {
			why = "needs a human decision"
		}
		recurrences := clip(payload, "recurrences", " (blocked %sx for the same cause)", 200)
		return told{line: "🛑 " + named + " routed to TRIAGE — " + why + recurrences + clip(payload, "reason", ": %s", 160)}, true
	case board.EventGaveUp:
		count := "it kept failing"
		if times := value(payload, "failures"); times != nil {
			count = fmt.Sprintf("it failed %d times in a row", whole(times))
		}
		last := clip(payload, "error", " (last: %s)", 160)
		return told{line: "⛔ " + named + " is now blocked: " + count + last + ". Fix the cause, then /kanban unblock " + task.ID +
			" (or /kanban reassign " + task.ID + " <profile>). Its log: /kanban log " + task.ID + "."}, true
	case board.EventTimedOut:
		span := "its time limit"
		if limit := value(payload, "limit_seconds"); limit != nil {
			span = fmt.Sprintf("its %d-minute limit", max(1, int(math.RoundToEven(float64(whole(limit))/60))))
		}
		return told{line: "⏱ " + named + " ran past " + span + " and was stopped; it will be retried automatically."}, true
	case board.EventBlocked:
		return told{line: "⏸ " + named + " blocked" + clip(payload, "reason", ": %s", 160)}, true
	case board.EventCrashed:
		return told{line: "✖ " + named + " — its worker stopped unexpectedly; it will be retried automatically."}, true
	case board.EventStatus:
		return told{line: "🔄 " + named + " → " + text(value(payload, "status"))}, true
	}
	return told{}, false
}

// How a ping names the task: the board, the profile it is given to when it is given to one, and its id
func head(slug string, task board.Task) string {
	given := ""
	if task.Assignee != "" {
		given = "@" + task.Assignee + " "
	}
	return tag(slug) + given + "Kanban " + task.ID
}

// The board a ping is of, before what it names
func tag(slug string) string {
	return "[" + slug + "] "
}

// The text on a line of its own below what comes before it, nothing for none
func below(text string) string {
	if text == "" {
		return ""
	}
	return "\n" + text
}

// What a wake says of an event of the kind
func phrase(kind string) string {
	switch kind {
	case board.EventCompleted:
		return "completed"
	case board.EventGaveUp:
		return "gave up (retries exhausted)"
	case board.EventCrashed:
		return "crashed (worker exited); dispatcher will retry"
	case board.EventTimedOut:
		return "timed out; dispatcher will retry"
	case board.EventBlocked:
		return "blocked; needs attention"
	case board.EventReview:
		return "handed off for review; the implementation is done"
	case board.EventChanges:
		return "review requested changes (BLOCK); implementation is not approved"
	case board.EventBlockLoop:
		return "routed to triage after repeated blocks; orchestration attention needed"
	}
	return "status changed"
}

// What the session that follows the task is told of the events, so it decides what comes next; empty when none of them hands it a
// decision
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
	out := "[kanban] Task " + task.ID + " " + strings.Join(status, ", ") + ".\nTitle: " + strs.Head(task.Title, 120) + "\nAssignee: " +
		assignee + "\nBoard: " + slug + "\n\nCheck the result or decide the next step."
	if handoff != "" {
		out += "\nResult: " + handoff
	}
	if review != "" {
		out += "\nReview feedback: " + review + "\nInspect the existing card and its current review run; return work to the same " +
			"implementation task. Do not treat this BLOCK as approval and do not create a duplicate task."
	}
	return out + "\n\nThis is an automatic task-status notification, not a request to decompose the task again. Inspect the current board " +
		"before creating follow-up tasks; do not recreate tasks or graphs that already exist."
}

// Whether the event tells of trouble rather than of a decision someone made, which a chat that keeps warnings out is not pinged for: a
// crash, a time out, a task that gave up, a block that waits on no person's answer, and a task put back in blocked or triage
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

// Paths of this computer a reviewer's words may name, from the start of a word
var localPath = regexp.MustCompile(`/(?:Users|home|private|tmp|var|etc|workspace)/[^\s,;]+|[A-Za-z]:\\[^\s,;]+`)

// Words of a reviewer as a chat is shown them: their secrets masked, the values of secret named assignments such as password=… among
// them, each path of this computer they name shown as [local path], on one line and at most limit characters
func reviewed(said any, limit int) string {
	words := redact.File(text(said), true)
	var out strings.Builder
	last := 0
	for _, at := range localPath.FindAllStringIndex(words, -1) {
		// A path inside a word or an address, such as https://host/home/x, is no path of this computer
		if before, _ := utf8.DecodeLastRuneInString(words[:at[0]]); at[0] > 0 && (before == '_' || before == ':' || before == '/' ||
			unicode.IsLetter(before) || unicode.IsDigit(before)) {
			continue
		}
		out.WriteString(words[last:at[0]])
		out.WriteString("[local path]")
		last = at[1]
	}
	out.WriteString(words[last:])
	return strs.Fit(strs.Line(out.String()), limit, "…")
}

// The form filled with the first limit characters of the value the payload holds under the key, nothing when it holds none
func clip(payload map[string]any, key, form string, limit int) string {
	given := value(payload, key)
	if given == nil {
		return ""
	}
	return fmt.Sprintf(form, strs.Head(text(given), limit))
}

// Value the payload holds under the key when it is set: true, a number other than zero, or text, a list or an object that is not empty;
// nil otherwise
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

// A value of a payload as words: text as it is, a number without a needless fraction, nothing for none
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

// A number of a payload as a whole one, zero for no number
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

// First line of the text once trimmed, at most limit characters
func firstLine(s string, limit int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strs.Head(strings.TrimRight(line, "\r"), limit)
}
