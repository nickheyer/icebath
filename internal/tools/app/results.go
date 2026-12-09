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

// failureOpen is the row limit for a failure that shows unfolded. The limit does not count the head sentence
const failureOpen = 6

// Decode reads the JSON value at the start of the result into the given value and ignores the notes that the agent added after the
// value. It returns false when the result does not start with a complete JSON object or list, for example when the result was cut short
func (c Call) Decode(into any) bool {
	text := strings.TrimSpace(tools.Unwrapped(c.Result))
	if text == "" || text[0] != '{' && text[0] != '[' {
		return false
	}
	return json.NewDecoder(strings.NewReader(text)).Decode(into) == nil
}

// Args reads the call arguments from the model into the given value, and treats empty arguments as an empty object. It returns false
// when the arguments are not a JSON object
func (c Call) Args(into any) bool {
	return json.Unmarshal([]byte(cmp.Or(strings.TrimSpace(c.Arguments), "{}")), into) == nil
}

// Text splits text into the rows that a window shows. It strips escape sequences, keeps only the text after the last carriage return in
// each line, which is what a terminal shows when a program draws over the line, turns tabs into spaces, trims trailing spaces, and drops
// blank lines at both ends. The text comes from a tool, a peer or a stored session, so after the carriage return cut each row also goes
// through term.SanitizeDisplay: the bell, a backspace, a C1 control or an escape sequence that ansi.Strip missed would still act on
// the terminal, and a byte that is not UTF-8 becomes U+FFFD. Then term.StripToolMetadata removes the bidi controls that would turn the
// row around and the TAG characters a terminal never shows, which keeps a valid emoji tag sequence whole. It returns nil when text is blank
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

// Notes returns rows in the accent tone for notes that the tool added for the model and that the user should read too, for example a
// warning
func Notes(look theme.Theme, notes ...string) []string {
	var rows []string
	for _, note := range notes {
		for _, line := range Text(note) {
			rows = append(rows, render.Warm(line, look))
		}
	}
	return rows
}

// Failure returns the view for a failed call. The sentence that explains the failure is the head, and the remaining lines go under it. The
// text comes from the tool Display text, then the error in the result, then the result message, then the result text when that text is
// not JSON. For a call that did not fail and that its view could not read, Failure shows the saved file when the result was too long and
// went to a file, then the tool display text, then the result text when that text is not JSON. It returns nil when the call has no text
// that the user can read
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

// reason returns the words that explain why a call failed: the tool Display text, otherwise the error or message in the result JSON,
// otherwise the result text when that text is not JSON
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

// said returns the words in an error value: a string unchanged, for an object the text under a common API name such as message, detail or
// error, otherwise the object fields in words, and for a list the words from each item on separate lines. It returns an empty string when
// the value has no words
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

// structured reports whether text starts like a JSON object or list, complete, cut short or followed by notes. The user never sees such
// text unchanged
func structured(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && (text[0] == '{' || text[0] == '[')
}

// Displayed returns the text that the tool showed the user instead of its result, for a view that shows nothing else about the call. The
// first line is the head and the remaining lines go under it. It returns nil when the display text is missing, is JSON or is a data URL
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

// unread returns the view for a call that did not fail but has a result that its view could not read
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

// Saved returns the view for a result that went to a file because it was too long for the session. It returns nil when the result stayed
// in the session or when the tool showed the user its own display text instead of the result
func Saved(call Call, look theme.Theme) *Shown {
	if call.Display != "" {
		return nil
	}
	return spilled(call, look)
}

// spilled returns the view for a result that went to a file because it was too long for the session, even when the tool has its own
// display text. The view folds under a head that reports the move and the file size. Its rows are the start of the result that the model
// got, and it keeps the saved file, which the window reads and shows in full once the fold opens
func spilled(call Call, look theme.Theme) *Shown {
	path, size, preview, ok := tools.Saved(tools.Unwrapped(call.Result))
	if !ok {
		return nil
	}
	head := "Too long for the session, so it went to a file"
	if size != "" {
		head += " · " + size
	}
	rows := Text(preview)
	return &Shown{Head: render.Dim(head, look), Rows: rows, Kept: []KeptText{{Path: path, To: len(rows)}}}
}
