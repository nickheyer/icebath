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

// openRows is the number of rows a result shows open before it folds.
const openRows = 12

// Views for the browser tools
type views struct{}

func newViews() views { return views{} }

// browser_exec shows the step its code names and what it printed under the screenshot it took, browser_cdp the browser's reply,
// browser_dialog the pop-up it answered, browser_vault what it filled or found saved
func (v views) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: browsertools.Exec, Line: execLine, Result: v.execResult},
		{Tool: browsertools.CDP, Result: v.cdpResult},
		{Tool: browsertools.Dialog, Line: dialogLine, Result: dialogResult},
		{Tool: browsertools.Vault, Line: vaultLine, Result: vaultResult},
	}
}

// The step the code says it takes, read from the comment on its first line, which the model writes for the user. Empty when that line is
// not a comment or is a #! line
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
			return strings.TrimSpace(label)
		}
	}
	return ""
}

// A page script result: what it printed, how it exited and the screenshot it took
type ran struct {
	Code       int    `json:"exit_code"`
	Output     string `json:"output"`
	Stderr     string `json:"stderr"`
	Screenshot string `json:"screenshot_path"`
	Real       string `json:"real_profile_unavailable"`
}

// execResult shows the screenshot the script took and every line it printed. A script that failed is headed by the last line of its errors,
// and every line of its errors follows what it printed.
func (v views) execResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r ran
	if !call.Decode(&r) {
		// A result too long for the session that went to a file, which the guard leaves to a view when the call carries a screenshot
		return toolsapp.Saved(toolsapp.Call{Result: call.Result}, look)
	}
	data, _, _ := generation.Inline(call.Display)
	picture := toolsapp.PictureOf(data, r.Screenshot, 0)
	shown := &toolsapp.Shown{Pictures: toolsapp.Pictures(picture)}
	var notes []string
	if r.Real != "" {
		notes = toolsapp.Notes(look, "Your own browser profile could not be used, so the page opened signed out of your sites.")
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

// Why a script stopped: the last line of its errors, such as the exception Python raised, without the tool name prefix on a refusal
func stopped(r ran) string {
	lines := toolsapp.Text(r.Stderr)
	if len(lines) == 0 {
		return "It stopped with exit code " + strconv.Itoa(r.Code)
	}
	return strings.TrimPrefix(strings.TrimSpace(lines[len(lines)-1]), browsertools.Exec+": ")
}

// The reply the browser sent, base64 in it said by its size. A screenshot drawn in its place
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

// How the call answers the pop-up, with the text it typed into a prompt
func dialogLine(call toolsapp.Call) string {
	var args struct {
		Action string `json:"action"`
		Prompt string `json:"prompt_text"`
	}
	if !call.Args(&args) || args.Action == "" {
		return ""
	}
	if text := strs.Line(args.Prompt); text != "" && args.Action == "accept" {
		return "accept with “" + text + "”"
	}
	return args.Action
}

// The word for each pop-up kind
var dialogKinds = map[string]string{"alert": "alert", "confirm": "confirmation", "prompt": "prompt", "beforeunload": "warning before leaving"}

// The pop-up answered and the text it showed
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
	kind := dialogKinds[r.Dialog.Type]
	if kind == "" {
		kind = "pop-up"
	}
	return &toolsapp.Shown{Head: render.Dim(verb+" the "+kind, look), Rows: toolsapp.Text(r.Dialog.Message), Open: true}
}

// A vault call answer: the saved items, or what it filled, saved or unlocked and where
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

// The host in an origin, which is the site a user sees
func site(origin string) string {
	if _, host, ok := strings.Cut(origin, "://"); ok {
		return host
	}
	return origin
}

// Text and a detail after it, the text alone when there is no detail
func detailed(text, detail string) string {
	if detail == "" {
		return text
	}
	return text + " · " + detail
}

// The vault call action, plus its site or manager once the call answered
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
		return detailed("unlock", r.Display)
	}
	return ""
}

// The words for a filled item, by its kind
var filledWords = map[string]string{"login": "the password", "payment": "the card", "address": "the address"}

// The name shown for each saved item kind
var kindWords = map[string]string{"login": "Account", "payment": "Card", "address": "Address"}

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
		if r.Already {
			return &toolsapp.Shown{Head: render.Dim(r.Display+" was already unlocked", look)}
		}
		return &toolsapp.Shown{Head: render.Good(r.Display+" unlocked", look)}
	case "save_login":
		shown := &toolsapp.Shown{Head: render.Good("Saved the account for "+site(r.Origin), look), Open: true}
		if r.Identity != "" {
			shown.Rows = append(shown.Rows, render.Dim("Signs in as "+r.Identity, look))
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
		head = render.Good("Filled "+strs.Filled(filledWords[r.Kind], strs.Count(r.Filled, "field")), look)
	}
	if where := site(r.Origin); where != "" {
		head += render.Dim(" · "+where, look)
	}
	return &toolsapp.Shown{Head: head}
}

// vaultList shows each saved item on its own line with its name, kind, site and account, wrapped whole at the view's width, then the
// managers locked and those that could not be read.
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
		parts := []string{strs.Filled(kindWords[item.Kind], strs.Capital(item.Kind))}
		for _, part := range []string{where, item.Identity} {
			if part != "" {
				parts = append(parts, part)
			}
		}
		shown.Rows = append(shown.Rows, item.Label+render.Dim(" · "+strings.Join(parts, " · "), look))
	}
	for _, locked := range r.Locked {
		shown.Rows = append(shown.Rows, render.Dim(locked.Display+" is locked", look))
	}
	for _, failed := range r.Errors {
		shown.Rows = append(shown.Rows, toolsapp.Notes(look, strs.Full(failed.Display+" could not be read: "+failed.Error))...)
	}
	shown.Open = len(shown.Rows) <= openRows
	return shown
}
