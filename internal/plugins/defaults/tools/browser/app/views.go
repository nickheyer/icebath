package app

import (
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/generation"
	browsertools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// openRows is the maximum number of rows shown before folding a tool result.
const openRows = 12

// views provides TUI result renderers for browser tools.
type views struct{}

func newViews() views { return views{} }

// Views returns tool result renderers for browser_exec, browser_cdp, browser_dialog, and browser_vault.
func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: browsertools.Exec, Line: execLine, Result: v.execResult},
		{Tool: browsertools.CDP, Result: v.cdpResult},
		{Tool: browsertools.Dialog, Line: dialogLine, Result: dialogResult},
		{Tool: browsertools.Vault, Line: vaultLine, Result: vaultResult},
	}
}

// execLine extracts a summary label from the first non-shebang comment line in code.
func execLine(call toolsapp.Call) string {
	var args struct {
		Code string `json:"code"`
	}
	if !call.Args(&args) {
		return ""
	}
	for line := range strings.SplitSeq(args.Code, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			label, comment := strings.CutPrefix(line, "#")
			if !comment || strings.HasPrefix(label, "!") {
				return ""
			}
			return render.CleanLine(label)
		}
	}
	return ""
}

// ran decodes a browser_exec tool result.
type ran struct {
	Code       int    `json:"exit_code"`
	Output     string `json:"output"`
	Stderr     string `json:"stderr"`
	Screenshot string `json:"screenshot_path"`
	Real       string `json:"real_profile_unavailable"`
}

// execResult formats browser_exec screenshots, stdout, and stderr lines.
func (v views) execResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r ran
	if !call.Decode(&r) {
		// Truncated outputs saved to a file may still include a screenshot.
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	data, _, _ := generation.Inline(call.Display)
	picture := toolsapp.PictureOf(data, r.Screenshot, 0)
	shown := &toolsapp.Shown{Pictures: toolsapp.Pictures(picture)}
	var notes []string
	if r.Real != "" {
		notes = toolsapp.Notes(look, "Could not use your browser profile, so the page opened without your existing sessions.")
	}
	output := toolsapp.Text(r.Output)
	switch {
	case r.Code != 0:
		shown.Head = render.Bad(strs.Full(stopped(r)), look)
	case len(output) > 0:
		shown.Head = render.Dim(strs.Count(len(output), "line"), look)
	case picture != nil:
		shown.Head = render.Dim("Screenshot", look)
	default:
		shown.Head = render.Dim("Done", look)
	}
	var errors []string
	if r.Code != 0 {
		for _, line := range toolsapp.Text(r.Stderr) {
			errors = append(errors, render.Bad(line, look))
		}
	}
	shown.Rows = render.Blocks(notes, output, errors)
	shown.Open = picture != nil || len(shown.Rows) <= openRows
	return shown
}

// stopped extracts the final stderr line (without the tool prefix) or formats the exit code.
func stopped(r ran) string {
	lines := toolsapp.Text(r.Stderr)
	if len(lines) == 0 {
		return "Exited with code " + strconv.Itoa(r.Code)
	}
	return strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), browsertools.Exec+": ")
}

// cdpResult renders a CDP command screenshot or summarizes its JSON response.
func (v views) cdpResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Method string `json:"method"`
		Result any    `json:"result"`
	}
	decoded := call.Decode(&r)
	data, _, _ := generation.Inline(call.Display)
	if picture := toolsapp.PictureOf(data, "", 0); picture != nil {
		return &toolsapp.Shown{Head: render.Dim("Screenshot", look), Pictures: toolsapp.Pictures(picture), Open: true}
	}
	if !decoded {
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	reply := browsertools.Opaque(r.Method, r.Result, func(data string) any { return strs.Bytes(int64(len(data)*3/4)) + " of data" })
	if object, ok := reply.(map[string]any); ok && len(object) == 0 {
		return &toolsapp.Shown{Head: render.Dim("Done", look)}
	}
	rows := toolsapp.Outline(reply, width, look)
	return &toolsapp.Shown{Head: render.Dim("Reply", look), Rows: rows, Open: len(rows) <= openRows}
}

// dialogLine formats a concise summary of the browser_dialog action.
func dialogLine(call toolsapp.Call) string {
	var args struct {
		Action string `json:"action"`
		Prompt string `json:"prompt_text"`
	}
	if !call.Args(&args) || args.Action == "" {
		return ""
	}
	if text := render.CleanLine(args.Prompt); text != "" && args.Action == "accept" {
		return "accept with “" + text + "”"
	}
	return render.CleanLine(args.Action)
}

// dialogKind returns the display label for a browser dialog type, or "" for an unknown type.
func dialogKind(kind string) string {
	switch kind {
	case "alert":
		return "alert"
	case "confirm":
		return "confirmation"
	case "prompt":
		return "prompt"
	case "beforeunload":
		return "warning before leaving"
	}
	return ""
}

// dialogResult formats the handled dialog type and message.
func dialogResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var r struct {
		Action string `json:"action"`
		Dialog struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"dialog"`
	}
	if !call.Decode(&r) {
		return nil
	}
	verb := "Accepted"
	if r.Action == "dismiss" {
		verb = "Dismissed"
	}
	kind := dialogKind(r.Dialog.Type)
	if kind == "" {
		kind = "pop-up"
	}
	return &toolsapp.Shown{Head: render.Dim(verb+" the "+kind, look), Rows: toolsapp.Text(r.Dialog.Message), Open: true}
}

// vaulted decodes a browser_vault tool result.
type vaulted struct {
	Display  string   `json:"display_name"`
	Already  bool     `json:"already_unlocked"`
	Kind     string   `json:"kind"`
	Filled   int      `json:"filled_fields"`
	Origin   string   `json:"origin"`
	Identity string   `json:"identifier"`
	Error    string   `json:"error"`
	Fill     *vaulted `json:"fill"`
	Items    []struct {
		Label     string `json:"label"`
		Kind      string `json:"kind"`
		Origin    string `json:"origin"`
		Identity  string `json:"identifier"`
		Available bool   `json:"available"`
	} `json:"items"`
	Locked []struct {
		Display string `json:"display_name"`
	} `json:"locked"`
	Errors []struct {
		Display string `json:"display_name"`
		Error   string `json:"error"`
	} `json:"errors"`
}

// site extracts the host portion from an origin URL.
func site(origin string) string {
	origin = render.CleanLine(origin)
	if _, host, ok := strings.Cut(origin, "://"); ok {
		return host
	}
	return origin
}

// detailed joins text and detail with a separator when detail is non-empty.
func detailed(text, detail string) string {
	if detail == "" {
		return text
	}
	return text + " · " + detail
}

// vaultLine summarizes a browser_vault action and target site or manager.
func vaultLine(call toolsapp.Call) string {
	var args struct {
		Action string `json:"action"`
	}
	if !call.Args(&args) {
		return ""
	}
	var r vaulted
	call.Decode(&r)
	switch args.Action {
	case "list":
		return "saved items"
	case "fill":
		return detailed("fill", site(r.Origin))
	case "save_login":
		return detailed("save account", site(r.Origin))
	case "enter_code":
		return detailed("enter code", site(r.Origin))
	case "unlock":
		return detailed("unlock", render.CleanLine(r.Display))
	}
	return ""
}

// filledWord returns the display noun for an autofilled item type, or "" for an unknown type.
func filledWord(kind string) string {
	switch kind {
	case "login":
		return "the password"
	case "payment":
		return "the card"
	case "address":
		return "the address"
	}
	return ""
}

// kindWord returns the display label for a saved vault item type, or "" for an unknown type.
func kindWord(kind string) string {
	switch kind {
	case "login":
		return "Account"
	case "payment":
		return "Card"
	case "address":
		return "Address"
	}
	return ""
}

// vaultResult shows the saved items, or what was filled, saved or unlocked, by the call's action.
func vaultResult(call toolsapp.Call, _ int, look theme.Theme) *toolsapp.Shown {
	var args struct {
		Action string `json:"action"`
	}
	var r vaulted
	if !call.Args(&args) || !call.Decode(&r) {
		return nil
	}
	switch args.Action {
	case "list":
		return vaultList(r, look)
	case "unlock":
		display := render.CleanLine(r.Display)
		if r.Already {
			return &toolsapp.Shown{Head: render.Dim(display+" was already unlocked", look)}
		}
		return &toolsapp.Shown{Head: render.Good(display+" unlocked", look)}
	case "save_login":
		shown := &toolsapp.Shown{Head: render.Good("Saved the account for "+site(r.Origin), look), Open: true}
		if id := render.CleanLine(r.Identity); id != "" {
			shown.Rows = append(shown.Rows, render.Dim("Signs in as "+id, look))
		}
		switch {
		case r.Fill != nil && r.Fill.Filled > 0:
			shown.Rows = append(shown.Rows, render.Dim("Filled the password", look))
		case r.Fill != nil:
			shown.Rows = append(shown.Rows, toolsapp.Notes(look, strs.Full(strs.Filled(r.Fill.Error, "No matching password field")))...)
		}
		return shown
	}
	head := render.Warm("Nothing was filled", look)
	switch {
	case r.Filled > 0 && args.Action == "enter_code":
		head = render.Good("Entered the code", look)
	case r.Filled > 0:
		head = render.Good("Filled "+strs.Filled(filledWord(r.Kind), strs.Count(r.Filled, "field")), look)
	}
	if where := site(r.Origin); where != "" {
		head += render.Dim(" · "+where, look)
	}
	return &toolsapp.Shown{Head: head}
}

// vaultList formats saved vault items, locked managers, and read errors.
func vaultList(r vaulted, look theme.Theme) *toolsapp.Shown {
	head := "Nothing saved"
	if len(r.Items) > 0 {
		head = strs.Count(len(r.Items), "saved item")
	}
	if len(r.Locked) > 0 {
		head += " · " + strs.Count(len(r.Locked), "manager") + " locked"
	}
	shown := &toolsapp.Shown{Head: render.Dim(head, look)}
	for _, item := range r.Items {
		where := site(item.Origin)
		if where == "" && item.Available {
			where = "Any site"
		}
		kind := render.CleanLine(item.Kind)
		parts := []string{strs.Filled(kindWord(kind), strs.Capital(kind))}
		for _, part := range []string{where, render.CleanLine(item.Identity)} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		shown.Rows = append(shown.Rows, render.CleanLine(item.Label)+render.Dim(" · "+strings.Join(parts, " · "), look))
	}
	for _, locked := range r.Locked {
		shown.Rows = append(shown.Rows, render.Dim(render.CleanLine(locked.Display)+" is locked", look))
	}
	for _, failed := range r.Errors {
		shown.Rows = append(shown.Rows, toolsapp.Notes(look, strs.Full(failed.Display+" could not be read: "+failed.Error))...)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}
