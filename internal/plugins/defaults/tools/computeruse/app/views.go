package app

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/generation"
	cutools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

const (
	// openRows is the maximum number of rows that a result shows open. A longer result starts folded.
	openRows = 12
	// longestWait is the wait limit, in seconds, that the driver applies.
	longestWait = 30
)

// desk draws the computer_use tool calls.
type desk struct{}

// Views returns the computer_use tool call renderer.
func (d desk) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: cutools.Name, Line: actionLine, Result: d.result}}
}

// word formats a scalar JSON value as plain text, or "" for other types.
func word(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

// plain flattens text to a single line after stripping ANSI escape sequences.
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// spot formats an element index or x, y coordinate from args, or "" if neither is present.
func spot(args map[string]any, element, point string) string {
	if n, ok := args[element].(float64); ok {
		return "#" + strconv.Itoa(int(n))
	}
	if xy, ok := args[point].([]any); ok && len(xy) == 2 {
		if x, y := word(xy[0]), word(xy[1]); x != "" && y != "" {
			return x + ", " + y
		}
	}
	return ""
}

// at formats a target suffix (" #N" or " at x, y") for an action line.
func at(args map[string]any, element, point string) string {
	where := spot(args, element, point)
	switch {
	case where == "":
		return ""
	case strings.HasPrefix(where, "#"):
		return " " + where
	}
	return " at " + where
}

// quoted wraps a single-line plain representation of value in double curly quotes.
func quoted(value any) string {
	return "“" + strs.Line(plain(word(value))) + "”"
}

// actionLine returns what the call does on the screen: the action and its target.
func actionLine(call toolsapp.Call) string {
	var args map[string]any
	if !call.Args(&args) {
		return ""
	}
	action := strings.ToLower(strings.TrimSpace(word(args["action"])))
	switch action {
	case "click", "double_click", "right_click", "middle_click":
		return strings.ReplaceAll(action, "_", "-") + at(args, "element", "coordinate")
	case "drag":
		from, to := spot(args, "from_element", "from_coordinate"), spot(args, "to_element", "to_coordinate")
		if from == "" || to == "" {
			return "drag"
		}
		return "drag " + from + " to " + to
	case "scroll":
		return "scroll " + strs.Filled(word(args["direction"]), "down") + at(args, "element", "coordinate")
	case "type":
		return "type " + quoted(args["text"])
	case "key":
		return strings.TrimSpace("press " + word(args["keys"]))
	case "set_value":
		return "set" + at(args, "element", "") + " to " + quoted(args["value"])
	case "focus_app":
		return strings.TrimSpace("switch to " + word(args["app"]))
	case "capture":
		return strings.TrimSpace("capture " + word(args["app"]))
	case "wait":
		return "wait " + strs.Span(waited(args["seconds"]))
	case "list_apps":
		return "apps"
	case "list_windows":
		return "windows"
	}
	return strings.ReplaceAll(action, "_", " ")
}

// waited converts seconds to a clamped duration between 0 and longestWait, defaulting to 1s.
func waited(value any) time.Duration {
	seconds, ok := value.(float64)
	if !ok {
		seconds = 1
	}
	return time.Duration(min(max(seconds, 0), longestWait) * float64(time.Second))
}

// outcome decodes the computer_use tool result for display.
type outcome struct {
	OK      *bool  `json:"ok"`
	Message string `json:"message"`
	Verdict struct {
		Decision string `json:"decision"`
	} `json:"verdict"`
	Apps    []any `json:"apps"`
	Windows []struct {
		App    string `json:"app_name"`
		Title  string `json:"title"`
		Hidden bool   `json:"off_screen"`
	} `json:"windows"`
	cutools.Screen
}

// result shows how the action went, the captured screen and its elements, or the listed apps and windows.
func (d desk) result(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var args map[string]any
	call.Args(&args)
	action := strings.ToLower(strings.TrimSpace(word(args["action"])))
	var r outcome
	decoded := call.Decode(&r)
	screen, captured := r.Screen, decoded && r.Mode != ""
	if !captured {
		screen, captured = cutools.ReadSummary(call.Result)
	}
	if !decoded && !captured {
		// Pass a display-free Call to Saved so large results with screenshots still summarize cleanly.
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	switch action {
	case "list_apps":
		return apps(r.Apps, width, look)
	case "list_windows":
		return windows(r, look)
	}
	shown := &toolsapp.Shown{}
	if captured {
		data, _, _ := generation.Inline(call.Display)
		shown.Pictures = toolsapp.Pictures(toolsapp.PictureOf(data, "", 0))
		if action != "capture" {
			shown.Rows = append(shown.Rows, screenHead(screen, look))
		}
		shown.Rows = append(shown.Rows, screenRows(screen, width, look)...)
	}
	switch {
	case action == "capture" || captured && r.OK == nil:
		shown.Head = screenHead(screen, look)
	case r.OK != nil && !*r.OK:
		shown.Head = render.Bad(strs.Full(strs.Filled(r.Message, "Action failed")), look)
	case action == "wait":
		shown.Head = render.Dim("Waited "+strs.Span(waited(args["seconds"])), look)
	case action == "focus_app":
		shown.Head = render.Good(strings.TrimSpace("Switched to "+word(args["app"])), look)
	case r.Verdict.Decision == "done":
		shown.Head = render.Good("Done", look)
	case r.Verdict.Decision == "escalate":
		shown.Head = render.Warm("Action may not have taken effect", look)
	default:
		shown.Head = render.Dim("Sent, not confirmed", look)
	}
	shown.Open = len(shown.Pictures) > 0 || len(shown.Rows) <= openRows
	return shown
}

// screenHead renders the captured app, window title, and element count.
func screenHead(s cutools.Screen, look theme.Theme) string {
	var parts []string
	if app := plain(s.App); app != "" {
		parts = append(parts, render.Heading(app, look))
	}
	if title := plain(s.Title); title != "" {
		parts = append(parts, render.Dim(title, look))
	}
	switch {
	case s.Unchanged:
		parts = append(parts, render.Dim("Unchanged", look))
	case s.Total > 0:
		parts = append(parts, render.Dim(strs.Count(s.Total, "element"), look))
	case len(parts) == 0:
		parts = append(parts, render.Dim("Screen", look))
	}
	return strings.Join(parts, render.Dim(" · ", look))
}

// screenRows formats captured UI elements as a table, noting when the full screen has more elements.
func screenRows(s cutools.Screen, width int, look theme.Theme) []string {
	cells := make([][]string, len(s.Elements))
	for i, c := range s.Elements {
		cells[i] = []string{render.Dim("#"+strconv.Itoa(c.Index), look), render.Dim(plain(c.Role), look), plain(c.Label)}
	}
	var rows []string
	if len(cells) > 0 {
		rows = strings.Split(render.Table([]render.Column{{Right: true}, {}, {Flex: 1}}, cells, width, look), "\n")
	}
	if s.Total > len(s.Elements) {
		rows = append(rows, render.Dim(fmt.Sprintf("Captured %d of %s.", len(s.Elements), strs.Count(s.Total, "element")), look))
	}
	return rows
}

// apps formats running applications as a two-column table.
func apps(items []any, width int, look theme.Theme) *toolsapp.Shown {
	shown := &toolsapp.Shown{Head: render.Dim("No apps", look)}
	var cells [][]string
	for _, item := range items {
		switch v := item.(type) {
		case string:
			cells = append(cells, []string{plain(v), ""})
		case map[string]any:
			cells = append(cells, []string{plain(strs.Filled(word(v["name"]), word(v["app_name"]))), render.Dim(plain(word(v["bundle_id"])), look)})
		}
	}
	if len(cells) > 0 {
		shown.Head = render.Dim(strs.Count(len(cells), "app"), look)
		shown.Rows = strings.Split(render.Table([]render.Column{{}, {Flex: 1}}, cells, width, look), "\n")
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}

// windows formats visible and hidden windows with app and title.
func windows(r outcome, look theme.Theme) *toolsapp.Shown {
	shown := &toolsapp.Shown{Head: render.Dim("No windows", look)}
	for _, w := range r.Windows {
		row := plain(w.App)
		if title := plain(w.Title); title != "" {
			row += render.Dim(" · "+title, look)
		}
		if w.Hidden {
			row += render.Dim(" · hidden", look)
		}
		shown.Rows = append(shown.Rows, row)
	}
	if len(shown.Rows) > 0 {
		shown.Head = render.Dim(strs.Count(len(shown.Rows), "window"), look)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}
