package app

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Rows of a failure that show without being unfolded, the sentence that heads them aside
const failureOpen = 6

// Reads the JSON value the result starts with into the value, past the notes the agent added after it. false when the result holds none,
// such as one cut short
func (c Call) Decode(into any) bool {
	text := strings.TrimSpace(tools.Unwrapped(c.Result))
	if text == "" || text[0] != '{' && text[0] != '[' {
		return false
	}
	return json.NewDecoder(strings.NewReader(text)).Decode(into) == nil
}

// Reads the arguments the model gave the call into the value. false when they are no JSON object
func (c Call) Args(into any) bool {
	return json.Unmarshal([]byte(cmp.Or(strings.TrimSpace(c.Arguments), "{}")), into) == nil
}

// Rows of text as a window shows them: escape sequences gone, each line as a program that drew over it with carriage returns left it, tabs
// as spaces, blank lines at its ends dropped. None for blank text
func Text(text string) []string {
	lines := strings.Split(ansi.Strip(strings.ReplaceAll(text, "\r\n", "\n")), "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		if at := strings.LastIndex(line, "\r"); at >= 0 {
			line = line[at+1:]
		}
		lines[i] = strings.TrimRight(strings.ReplaceAll(line, "\t", "    "), " ")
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

// The first rows, at most keep, and a last row counting the rest
func Clip(rows []string, keep int, look theme.Theme) []string {
	if len(rows) <= keep {
		return rows
	}
	return append(slices.Clone(rows[:keep]), render.Dim(strs.Count(len(rows)-keep, "more line"), look))
}

// Rows of notes the tool added for the model that the user should read too, such as a warning, in the accent tone
func Notes(look theme.Theme, notes ...string) []string {
	var rows []string
	for _, note := range notes {
		for _, line := range Text(note) {
			rows = append(rows, render.Warm(line, look))
		}
	}
	return rows
}

// A failed call as the sentence that says why, the lines after the first under it: what the tool told the user of it in Display, otherwise
// the error its result names, otherwise the message it gives, otherwise its text when that is no JSON. A call that did not fail, whose
// result its view could not read, reads as where the result went when it was saved to a file for being too long, otherwise as what the tool
// showed, otherwise as its text when that is no JSON. nil when nothing of it is for a person to read
func Failure(call Call, look theme.Theme) *Shown {
	if !call.Failed {
		return unread(call, look)
	}
	lines := Text(reason(call))
	if len(lines) == 0 {
		lines = []string{"It failed without saying why."}
	}
	rows := make([]string, len(lines)-1)
	for i, line := range lines[1:] {
		rows[i] = render.Dim(line, look)
	}
	return &Shown{Head: render.Bad(strs.Full(lines[0]), look), Rows: rows, Open: len(rows) <= failureOpen}
}

// Why a call failed in words: what the tool told the user of it, otherwise what its result says, read out of the JSON the error is given in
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

// What an error value says: a text as it is, the text an error object gives under the names APIs give it, otherwise the object's fields in
// words. Empty for none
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

// Whether a text opens as a JSON object or list, whole, cut short or with notes after it, which no person is shown as it is
func structured(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && (text[0] == '{' || text[0] == '[')
}

// What the tool showed the user in place of its result when it is text, for a view that shows nothing else of it: its first line the
// head and the rest under it. nil for none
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

// A result of a call that did not fail that its view could not read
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

// A result saved to a file for being too long for the session, as where it went. nil for a result kept whole, or one whose tool showed the
// person something of its own in its place
func Saved(call Call, look theme.Theme) *Shown {
	if call.Display != "" {
		return nil
	}
	return spilled(call, look)
}

// A result saved to a file for being too long for the session, as where it went, whatever the tool showed in its place
func spilled(call Call, look theme.Theme) *Shown {
	path, size, ok := tools.Saved(tools.Unwrapped(call.Result))
	if !ok {
		return nil
	}
	head := "Too long for the session, so it went to a file"
	if size != "" {
		head += " · " + size
	}
	return &Shown{Head: render.Dim(head, look), Rows: []string{path}, Open: true}
}
