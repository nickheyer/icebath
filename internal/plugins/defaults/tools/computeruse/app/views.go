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
	// Most rows a result shows open before it folds
	openRows = 12
	// Longest wait the driver takes, in seconds
	longestWait = 30
)

// View of computer_use
type desk struct{}

// computer_use shows what it did beside its title, and under it whether the input landed, the screen a capture took with the elements on
// it, or the apps and windows it listed
func (d desk) Views() []toolsapp.View {
	return []toolsapp.View{{Tool: cutools.Name, Line: actionLine, Result: d.result}}
}

// Text of an argument: a text as it is, a number or switch as written. Empty for anything else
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

// Text an app shows, on one line with the escape sequences it carries dropped
func plain(text string) string { return strs.Line(ansi.Strip(text)) }

// Where an input goes: the element numbered as a capture lists it, otherwise the point on the screen. Empty for neither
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

// Where an input goes, said after the action: on the element, or at the point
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

// What the call does on the screen: the action and what it acts on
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

// How long a wait lasts, as the driver bounds it: a second when not given
func waited(value any) time.Duration {
	seconds, ok := value.(float64)
	if !ok {
		seconds = 1
	}
	return time.Duration(min(max(seconds, 0), longestWait) * float64(time.Second))
}

// What computer_use answered: how an action went, the apps or windows listed, and the fields of a capture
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

// How the action went, the screen a capture took and the elements on it, or the apps and windows listed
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
		// A result too long for the session that went to a file, which the guard leaves to a view whose call carries a screenshot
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

// The window a capture took, how many elements it holds, or that the screen did not change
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

// The windows on the screen, front first, each its app and title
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
