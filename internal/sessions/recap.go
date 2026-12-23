package sessions

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Recap limits: the user and assistant messages a recap calls recent, the one-line preview lengths, and the list caps.
const (
	recapWindow = 20
	recapAsk    = 140
	recapReply  = 200
	recapFiles  = 5
	recapTools  = 5
)

// Recap summarizes a session's recent activity from its stored transcript. Building one makes no model call, so it is instant and free.
type Recap struct {
	Title string
	// Users, Assistants and Results count the session's user messages, assistant messages and tool results.
	Users, Assistants, Results int
	// RecentUsers and RecentAssistants count the same inside the recent window.
	RecentUsers, RecentAssistants int
	// Tools lists the tools called in the recent window, most used first.
	Tools []ToolCount
	// Files lists the distinct files the recent window's tool calls touched, newest first.
	Files []string
	// Ask and Reply are the latest user and assistant text in the recent window, each cut to one line.
	Ask, Reply string
}

// ToolCount is the number of calls made to one tool.
type ToolCount struct {
	Name  string
	Calls int
}

// Recapped builds the recap of messages, the session's model view. touched returns the files a tool call with these arguments reads or
// writes, already shortened for display, and may be nil.
func Recapped(title string, messages []*sessionsv1.Message, touched func(name, arguments string) []string) Recap {
	r := Recap{Title: title}
	r.Users, r.Assistants, r.Results = roleCounts(messages)
	window := recentWindow(messages)
	r.RecentUsers, r.RecentAssistants, _ = roleCounts(window)
	counts := map[string]int{}
	seen := map[string]bool{}
	// Walk newest first so the file list comes out newest first.
	for i := len(window) - 1; i >= 0; i-- {
		message := window[i]
		if message.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		calls := message.GetToolCalls()
		for j := len(calls) - 1; j >= 0; j-- {
			name := calls[j].GetName()
			if name == "" {
				continue
			}
			counts[name]++
			if touched == nil {
				continue
			}
			for _, path := range touched(name, calls[j].GetArguments()) {
				if path != "" && !seen[path] {
					seen[path] = true
					r.Files = append(r.Files, path)
				}
			}
		}
	}
	for name, calls := range counts {
		r.Tools = append(r.Tools, ToolCount{Name: name, Calls: calls})
	}
	slices.SortFunc(r.Tools, func(a, b ToolCount) int { return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Name, b.Name)) })
	r.Ask = recapLine(latestText(window, sessionsv1.Role_ROLE_USER), recapAsk)
	r.Reply = recapLine(latestText(window, sessionsv1.Role_ROLE_ASSISTANT), recapReply)
	return r
}

// Text writes the recap as plain lines of at most 80 characters, short enough for a chat bubble. id names the session when it has no
// title.
func (r Recap) Text(id string) string {
	var b strings.Builder
	b.WriteString("Session recap")
	if label := cmp.Or(recapLine(r.Title, 60), strs.Head(id, 8)); label != "" {
		b.WriteString(": " + label)
	}
	if r.Users+r.Assistants+r.Results == 0 {
		b.WriteString("\n  Nothing to recap yet: this session has no messages.")
		return b.String()
	}
	scope := strs.Count(r.RecentUsers, "user message") + " and " + strs.Count(r.RecentAssistants, "reply")
	if r.RecentUsers != r.Users || r.RecentAssistants != r.Assistants {
		scope += fmt.Sprintf(" (of %d and %d in total)", r.Users, r.Assistants)
	}
	fmt.Fprintf(&b, "\n  Recent: %s, %s", scope, strs.Count(r.Results, "tool result"))
	lines := 2
	if len(r.Tools) > 0 {
		used := make([]string, len(r.Tools))
		for i, tool := range r.Tools {
			used[i] = fmt.Sprintf("%s x%d", tool.Name, tool.Calls)
		}
		b.WriteString("\n  Tools used: " + capped(used, recapTools))
		lines++
	}
	if len(r.Files) > 0 {
		b.WriteString("\n  Files touched: " + capped(r.Files, recapFiles))
		lines++
	}
	if r.Ask != "" {
		b.WriteString("\n  Last ask: " + r.Ask)
		lines++
	}
	if r.Reply != "" {
		b.WriteString("\n  Last reply: " + r.Reply)
		lines++
	}
	if lines == 2 {
		b.WriteString("\n  No assistant activity yet in this window.")
	}
	return b.String()
}

// roleCounts counts user messages, assistant messages and tool results.
func roleCounts(messages []*sessionsv1.Message) (users, assistants, results int) {
	for _, message := range messages {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			users++
		case sessionsv1.Role_ROLE_ASSISTANT:
			assistants++
		case sessionsv1.Role_ROLE_TOOL:
			results++
		}
	}
	return users, assistants, results
}

// recentWindow returns the tail of messages holding at most recapWindow user and assistant messages; tool results ride along.
func recentWindow(messages []*sessionsv1.Message) []*sessionsv1.Message {
	count := 0
	for i := len(messages) - 1; i >= 0; i-- {
		if role := messages[i].GetRole(); role == sessionsv1.Role_ROLE_USER || role == sessionsv1.Role_ROLE_ASSISTANT {
			if count++; count >= recapWindow {
				return messages[i:]
			}
		}
	}
	return messages
}

// latestText returns the newest non-blank text written by role, or "".
func latestText(messages []*sessionsv1.Message, role sessionsv1.Role) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() != role {
			continue
		}
		if text := strings.TrimSpace(messages[i].GetText()); text != "" {
			return text
		}
	}
	return ""
}

// recapLine strips terminal escapes and control characters from stored text, which is untrusted for display, and cuts it to one line of
// at most limit runes.
func recapLine(text string, limit int) string {
	return strs.Fit(strs.Line(safetext.SanitizeDisplay(text)), limit, "...")
}

// capped joins the first limit items with commas and counts the rest.
func capped(items []string, limit int) string {
	if len(items) <= limit {
		return strings.Join(items, ", ")
	}
	return strings.Join(items[:limit], ", ") + fmt.Sprintf(" (+%d more)", len(items)-limit)
}
