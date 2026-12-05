// How the window shows session_search: what it looked for or read beside its title, the sessions a search found with the words that matched,
// the recent sessions, and the messages of a session read, with no id of a session or a message shown
package app

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	sessionsearchtools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/sessionsearch/tools"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Rows of a list of sessions that show without being unfolded
const listOpen = 10

// Words of the roles of messages, as a read lists them
var roles = map[string]string{"user": "You", "assistant": "Agent", "tool": "Tool", "system": "System"}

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

// What a read or a scroll tells of its session
type meta struct {
	When  string  `json:"when"`
	Title *string `json:"title"`
}

// One message of a session as a read shows it
type message struct {
	Role    string            `json:"role"`
	Content string            `json:"content"`
	Calls   []json.RawMessage `json:"tool_calls"`
	Anchor  bool              `json:"anchor"`
}

// What each shape of the tool answers, as far as the window shows it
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

// The words searched for, the session read once its title is known, or the recent sessions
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
	// The title alone is read of the result, the messages read skipped rather than copied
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

func result(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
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
		return transcript(r, look)
	}
	return nil
}

// When a session started as the window says a time, in the user's own zone whatever the zone of the profile the tool told it in, the words
// the tool gave it in when they read as no time
func started(when string) string {
	if at, err := time.Parse(sessionsearchtools.Layout, when); err == nil {
		return render.When(at)
	}
	return when
}

// titled returns a session's name as a user reads it: its title, otherwise its first words.
func titled(title *string, preview string) string {
	if title != nil && strs.Line(*title) != "" {
		return strs.Line(*title)
	}
	return strs.Line(preview)
}

// The sessions found, each under its title with when it started and the words that matched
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
			rows = append(rows, "  "+sessionsapp.Snippet(f.Snippet, look))
		}
	}
	return &toolsapp.Shown{Head: render.Dim(strs.Count(len(found), "session")+" found", look), Rows: rows, Open: len(rows) <= listOpen}
}

// The recent sessions, each by its title with when it was last used and how long it is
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
			about = append([]string{render.When(time.Unix(int64(session.Active), 0))}, about...)
		}
		shown.Rows = append(shown.Rows, titled(session.Title, session.Preview)+render.Dim(" · "+strings.Join(about, " · "), look))
	}
	return shown
}

// The messages of a session read, one line each under who wrote it, the one read around marked, folded under how many there are
func transcript(r answer, look theme.Theme) *toolsapp.Shown {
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
	// A long session read shows its first messages and its last, the ones between them counted
	gap := -1
	if r.Cut && r.Count > len(r.Messages) {
		gap = sessionsearchtools.ReadHead
	}
	// Who wrote each message takes the width of the widest writer and a column of space, so every message starts on one column
	label := func(m message) string { return cmp.Or(roles[m.Role], strs.Capital(m.Role)) }
	widest := 0
	for _, m := range r.Messages {
		widest = max(widest, ansi.StringWidth(label(m)))
	}
	for i, m := range r.Messages {
		if i == gap {
			shown.Rows = append(shown.Rows, render.Dim(strs.Count(r.Count-len(r.Messages), "more message")+" between", look))
		}
		who := label(m) + strings.Repeat(" ", widest-ansi.StringWidth(label(m))+1)
		text := strs.Line(m.Content)
		if text == "" && len(m.Calls) > 0 {
			text = render.Dim("Used "+strs.Count(len(m.Calls), "tool"), look)
		}
		row := render.Dim(who, look) + text
		if m.Anchor {
			row = render.Warm(who, look) + text
		}
		shown.Rows = append(shown.Rows, row)
	}
	return shown
}
