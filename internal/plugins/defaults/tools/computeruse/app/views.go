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

// Views returns the computer_use view. A call shows its action beside the title, and under the title whether the input landed, the
// captured screen and its elements, or the listed apps and windows.
func (d desk) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: cutools.Name, Line: actionLine, Result: d.result}}
}

// word returns an argument as text: a string unchanged, a number in plain decimal form, a switch as true or false, and an empty string
// for any other value.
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

// plain returns the text an app shows on one line and drops its escape sequences.
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// spot returns where an input goes: the element number from a capture, otherwise the point on the screen. It returns an empty string
// when the arguments have neither.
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

// at returns the target text that follows the action: the element number, or the word at and the point. It is empty when the input
// has no target.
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

// quoted returns text typed or set, whole on one line, in quotes.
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

// waited returns how long a wait lasts. It clamps the value to the driver range from 0 to longestWait seconds and uses one second when
// the value is missing.
func waited(value any) time.Duration {
	seconds, ok := value.(float64)
	if !ok {
		seconds = 1
	}
	return time.Duration(min(max(seconds, 0), longestWait) * float64(time.Second))
}

// outcome is the computer_use answer: how an action went, the listed apps or windows, and the capture fields.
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
		// The result was too long for the session and went to a file. Saved skips any call with a display, and this call has a
		// screenshot, so only the result goes to Saved.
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
		shown.Head = render.Bad(strs.Full(strs.Filled(r.Message, "It did not go through")), look)
	case action == "wait":
		shown.Head = render.Dim("Waited "+strs.Span(waited(args["seconds"])), look)
	case action == "focus_app":
		shown.Head = render.Good(strings.TrimSpace("Switched to "+word(args["app"])), look)
	case r.Verdict.Decision == "done":
		shown.Head = render.Good("Done", look)
	case r.Verdict.Decision == "escalate":
		shown.Head = render.Warm("It may not have landed", look)
	default:
		shown.Head = render.Dim("Sent, not confirmed", look)
	}
	shown.Open = len(shown.Pictures) > 0 || len(shown.Rows) <= openRows
	return shown
}

// screenHead returns the capture head: the app and the window title, then the element count or a note that the screen did not change.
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

// screenRows returns every captured element as a kit table at the width, each with the number an action uses for it. When the capture gave
// fewer elements than the screen has, one plain line says how many it gave.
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
		rows = append(rows, render.Dim(fmt.Sprintf("The capture gave %d of the screen's %s.", len(s.Elements), strs.Count(s.Total, "element")), look))
	}
	return rows
}

// apps returns the running apps as a kit table at the width, each by its name and bundle id.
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

// windows returns the windows on the screen, front first, with the app and the title for each window.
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
