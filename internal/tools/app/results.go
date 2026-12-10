package app

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// failureOpen is the body row threshold above which failure output starts collapsed.
const failureOpen = 6

// Decode unmarshals a leading JSON object or array from Result into into, ignoring trailing agent notes.
func (c Call) Decode(into any) bool {
	text := strings.TrimSpace(tools.Unwrapped(c.Result))
	if text == "" || text[0] != '{' && text[0] != '[' {
		return false
	}
	return json.NewDecoder(strings.NewReader(text)).Decode(into) == nil
}

// Args unmarshals Arguments into into, treating empty input as an empty JSON object.
func (c Call) Args(into any) bool {
	return json.Unmarshal([]byte(cmp.Or(strings.TrimSpace(c.Arguments), "{}")), into) == nil
}

// Text normalizes and splits text into terminal-safe display rows, stripping ANSI escapes, CR-overwritten prefixes, bidi controls, and trailing blanks.
func Text(text string) []string {
	lines := strings.Split(ansi.Strip(strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\r\n", "\n")), "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if at := strings.LastIndex(line, "\r"); at >= 0 {
			line = line[at+1:]
		}
		lines[i] = strings.TrimRight(render.Untab(term.StripToolMetadata(term.SanitizeDisplay(line))), " ")
	}
	start := slices.IndexFunc(lines, func(line string) bool { return line != "" })
	if start < 0 {
		return nil
	}
	end := len(lines)
	for lines[end-1] == "" {
		end--
	}
	return lines[start:end]
}

// Notes formats tool warnings or notes in the accent tone.
func Notes(look theme.Theme, notes ...string) []string {
	var rows []string
	for _, note := range notes {
		for _, line := range Text(note) {
			rows = append(rows, render.Warm(line, look))
		}
	}
	return rows
}

// Failure formats the view for a failed call (or an unhandled non-JSON call), falling back to Display text, JSON error fields, or raw output.
func Failure(call Call, look theme.Theme) *Shown {
	if !call.Failed {
		return unread(call, look)
	}
	lines := Text(reason(call))
	if len(lines) == 0 {
		lines = []string{"Failed with no error message."}
	}
	rows := make([]string, len(lines)-1)
	for i, line := range lines[1:] {
		rows[i] = render.Dim(line, look)
	}
	return &Shown{Head: render.Bad(strs.Full(lines[0]), look), Rows: rows, Open: len(rows) <= failureOpen}
}

// reason extracts an error message from Display, JSON error/message fields, or plain Result text.
func reason(call Call) string {
	if display := strings.TrimSpace(call.Display); display != "" && !structured(display) && !strings.HasPrefix(display, "data:") {
		return display
	}
	var body struct {
		Error   json.RawMessage `json:"error"`
		Message json.RawMessage `json:"message"`
	}
	if call.Decode(&body) {
		for _, raw := range []json.RawMessage{body.Error, body.Message} {
			var value any
			if len(raw) > 0 && json.Unmarshal(raw, &value) == nil {
				if text := said(value); text != "" {
					return text
				}
			}
		}
	}
	if text := strings.TrimSpace(tools.Unwrapped(call.Result)); !structured(text) {
		return text
	}
	return ""
}

// said extracts readable text from a decoded JSON error value.
func said(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case map[string]any:
		for _, name := range []string{"message", "detail", "error", "reason", "description", "title"} {
			if text := said(v[name]); text != "" {
				return text
			}
		}
		var parts []string
		for _, key := range sortedKeys(v) {
			if text, ok := scalar(v[key]); ok && v[key] != nil && text != "" {
				parts = append(parts, label(key)+" "+text)
			}
		}
		return strings.Join(parts, ", ")
	case []any:
		var parts []string
		for _, item := range v {
			if text := said(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	text, _ := scalar(value)
	return text
}

// structured reports whether text begins with a JSON object or array.
func structured(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && (text[0] == '{' || text[0] == '[')
}

// Displayed formats plain-text Display output into a Shown view, returning nil if Display is empty, JSON, or a data URL.
func Displayed(call Call, look theme.Theme) *Shown {
	display := strings.TrimSpace(call.Display)
	if display == "" || structured(display) || strings.HasPrefix(display, "data:") {
		return nil
	}
	lines := Text(display)
	if len(lines) == 0 {
		return nil
	}
	rows := make([]string, len(lines)-1)
	for i, line := range lines[1:] {
		rows[i] = render.Dim(line, look)
	}
	return &Shown{Head: lines[0], Rows: rows, Open: len(rows) <= contentOpen}
}

// unread formats a fallback view when a call's custom view returned nil.
func unread(call Call, look theme.Theme) *Shown {
	if shown := spilled(call, look); shown != nil {
		return shown
	}
	if shown := Displayed(call, look); shown != nil {
		return shown
	}
	text := strings.TrimSpace(tools.Unwrapped(call.Result))
	if text == "" || structured(text) {
		return nil
	}
	lines := Text(text)
	return &Shown{Head: render.Dim(strs.Count(len(lines), "line"), look), Rows: lines, Open: len(lines) <= contentOpen}
}

// Saved formats a view for results spilled to disk, unless custom Display text is set.
func Saved(call Call, look theme.Theme) *Shown {
	if call.Display != "" {
		return nil
	}
	return spilled(call, look)
}

// spilled formats a collapsible view for results spilled to a file, loading the full file on expand.
func spilled(call Call, look theme.Theme) *Shown {
	path, size, preview, ok := tools.Saved(tools.Unwrapped(call.Result))
	if !ok {
		return nil
	}
	head := "Output saved to file"
	if size != "" {
		head += " · " + size
	}
	rows := Text(preview)
	return &Shown{Head: render.Dim(head, look), Rows: rows, Kept: []KeptText{{Path: path, To: len(rows)}}}
}
