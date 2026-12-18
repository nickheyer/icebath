package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sessionsearchtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/sessionsearch/tools"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Maximum rows shown expanded in a session list; longer lists start collapsed
const listOpen = 10

// roleLabel returns the display label for a message role in a session transcript, or "" for a role without one.
func roleLabel(role string) string {
	switch role {
	case "user":
		return "You"
	case "assistant":
		return "Agent"
	case "tool":
		return "Tool"
	case "system":
		return "System"
	}
	return ""
}

func Register(registry *toolsapp.Registry) {
	registry.Register(views{})
}

type views struct{}

func (views) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: sessionsearchtools.Name, Line: line, Result: result}}
}

type arguments struct {
	Query   string `json:"query"`
	Session string `json:"session_id"`
	Around  any    `json:"around_message_id"`
}

// Session metadata returned by read or scroll results
type meta struct {
	When  string  `json:"when"`
	Title *string `json:"title"`
}

// Single message entry in a read result
type message struct {
	Role    string            `json:"role"`
	Content string            `json:"content"`
	Calls   []json.RawMessage `json:"tool_calls"`
	Anchor  bool              `json:"anchor"`
}

// Subset of tool response fields rendered in the UI
type answer struct {
	Mode     string          `json:"mode"`
	Results  json.RawMessage `json:"results"`
	Meta     meta            `json:"session_meta"`
	Count    int             `json:"message_count"`
	Cut      bool            `json:"truncated"`
	Messages []message       `json:"messages"`
	Warning  string          `json:"warning"`
	Rebuild  *struct {
		Percent int32 `json:"percent"`
	} `json:"index_rebuild"`
}

// Formats the summary line showing the query, session title, or recent sessions
func line(call toolsapp.Call) string {
	var args arguments
	call.Args(&args)
	if strings.TrimSpace(args.Session) == "" {
		if query := strs.Line(args.Query); query != "" {
			return query
		}
		return "recent sessions"
	}
	text := "a session"
	// Decode only session metadata to avoid copying all messages
	var r struct {
		Meta meta `json:"session_meta"`
	}
	if call.Decode(&r) && r.Meta.Title != nil && strs.Line(*r.Meta.Title) != "" {
		text = strs.Line(*r.Meta.Title)
	}
	if args.Around != nil {
		text += " · around a message"
	}
	return text
}

func result(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r answer
	if !call.Decode(&r) {
		return nil
	}
	switch r.Mode {
	case "discover":
		return discovered(r, look)
	case "browse":
		return browsed(r, look)
	case "read", "scroll":
		return transcript(r, width, look)
	}
	return nil
}

// Formats a session timestamp in the user's local timezone, returning raw text if unparseable
func started(when string) string {
	if at, err := time.Parse(sessionsearchtools.Layout, when); err == nil {
		return strs.When(at)
	}
	return when
}

// Returns the session title, falling back to its preview text
func titled(title *string, preview string) string {
	if title != nil && strs.Line(*title) != "" {
		return strs.Line(*title)
	}
	return strs.Line(preview)
}

// Renders discovery search results with titles, timestamps, and snippets
func discovered(r answer, look theme.Theme) *toolsapp.Shown {
	var found []struct {
		Title   *string `json:"title"`
		When    string  `json:"when"`
		Matched string  `json:"matched_role"`
		Snippet string  `json:"snippet"`
	}
	json.Unmarshal(r.Results, &found)
	var rows []string
	if r.Rebuild != nil {
		rows = append(rows, toolsapp.Notes(look, fmt.Sprintf("The search index is being rebuilt, %d%% done, so older sessions may be missing",
			r.Rebuild.Percent))...)
	}
	if len(found) == 0 {
		return &toolsapp.Shown{Head: render.Dim("Nothing found", look), Rows: rows, Open: true}
	}
	for _, f := range found {
		rows = append(rows, titled(f.Title, "")+render.Dim(" · "+started(f.When), look))
		if f.Matched != "session_title" && strs.Line(f.Snippet) != "" {
			rows = append(rows, render.Nested(1, sessionsapp.Snippet(f.Snippet, look)))
		}
	}
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(found), "session")+" found", look), Rows: rows, Open: len(rows) <= listOpen}
}

// Renders recent sessions with timestamps and message counts
func browsed(r answer, look theme.Theme) *toolsapp.Shown {
	var recent []struct {
		Title    *string `json:"title"`
		Preview  string  `json:"preview"`
		Active   float64 `json:"last_active"`
		Messages int     `json:"message_count"`
	}
	json.Unmarshal(r.Results, &recent)
	if len(recent) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No other sessions yet", look)}
	}
	shown := &toolsapp.Shown{Head: render.Dim(strs.Count(len(recent), "recent session"), look), Open: len(recent) <= listOpen}
	for _, session := range recent {
		about := []string{strs.Count(session.Messages, "message")}
		if session.Active > 0 {
			about = append([]string{strs.When(time.Unix(int64(session.Active), 0))}, about...)
		}
		shown.Rows = append(shown.Rows, titled(session.Title, session.Preview)+render.Dim(" · "+strings.Join(about, " · "), look))
	}
	return shown
}

// Renders transcript messages under role labels, highlighting the anchor message
func transcript(r answer, width int, look theme.Theme) *toolsapp.Shown {
	head := strs.Count(cmp.Or(r.Count, len(r.Messages)), "message")
	if r.Mode == "scroll" {
		head = strs.Count(len(r.Messages), "message") + " around one"
	}
	if when := started(r.Meta.When); when != "" && r.Meta.When != "unknown" {
		head += " · " + when
	}
	shown := &toolsapp.Shown{Head: render.Dim(head, look)}
	if r.Warning != "" {
		shown.Rows = append(shown.Rows, toolsapp.Notes(look, "From an earlier part of the same conversation")...)
	}
	// Truncated transcripts display head and tail messages separated by a gap count
	gap := -1
	if r.Cut && r.Count > len(r.Messages) {
		gap = sessionsearchtools.ReadHead
	}
	// Format each message as a labeled fact so message text aligns in one column
	var said []render.Fact
	for i, m := range r.Messages {
		if i == gap {
			said = append(said, render.Fact{Value: render.Dim(strs.Count(r.Count-len(r.Messages), "more message")+" between", look)})
		}
		text := strs.Line(m.Content)
		if text == "" && len(m.Calls) > 0 {
			text = render.Dim("Used "+strs.Count(len(m.Calls), "tool"), look)
		}
		if m.Anchor {
			text = render.Warm(text, look)
		}
		said = append(said, render.Fact{Label: cmp.Or(roleLabel(m.Role), strs.Capital(m.Role)), Value: text})
	}
	shown.Rows = append(shown.Rows, render.Facts(said, width, look)...)
	return shown
}
