package app

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	terminaltools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/terminal/tools"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Maximum output rows displayed expanded before collapsing under a summary header
const outputOpen = 10

// Registers transcript views for terminal and background process tool calls
type results struct{}

func (results) Views() []toolsapp.View {
	return []toolsapp.View{
		{Tool: terminaltools.Terminal, Line: commandLine, Result: commandResult, Fails: true},
		{Tool: terminaltools.Process, Line: processLine, Result: processResult},
	}
}

// Decoded terminal tool response fields rendered in the transcript
type outcome struct {
	Output      string  `json:"output"`
	ExitCode    *int    `json:"exit_code"`
	Error       *string `json:"error"`
	Status      string  `json:"status"`
	Summary     string  `json:"user_summary"`
	SessionID   string  `json:"session_id"`
	Pid         int     `json:"pid"`
	Cwd         string  `json:"cwd"`
	Recreated   string  `json:"environment_recreated"`
	FullOutput  string  `json:"full_output_path"`
	TotalChars  int     `json:"output_total_chars"`
	ExitMeaning string  `json:"exit_code_meaning"`
}

// Formats the summary line with the command's first line, extra line count, workdir, and background badge
func commandLine(call toolsapp.Call) string {
	var args struct {
		Command    string `json:"command"`
		Background bool   `json:"background"`
		Workdir    string `json:"workdir"`
	}
	if !call.Args(&args) {
		return ""
	}
	// Sanitize model-supplied command and workdir strings before display
	line, rest, more := strings.Cut(strings.TrimSpace(drawable(args.Command)), "\n")
	line = plain(line)
	if more {
		line += " · " + strs.Count(strings.Count(rest, "\n")+1, "more line")
	}
	if args.Workdir != "" {
		line += " · in " + plain(fsx.Tilde(args.Workdir))
	}
	if args.Background {
		line += " · background"
	}
	return line
}

// Renders terminal execution output, errors, or background process handoff status
func commandResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var r outcome
	if !call.Decode(&r) {
		if call.Failed {
			return toolsapp.Failure(call, look)
		}
		return nil
	}
	rows := toolsapp.Text(r.Output)
	switch {
	case r.Error != nil:
		reason := cmp.Or(plain(r.Summary), plain(*r.Error))
		head := render.Bad(strs.Full(reason), look)
		if r.Status == "blocked" {
			head = render.Warm(strs.Full(reason), look)
		}
		return &toolsapp.Shown{Head: head, Rows: rows, Open: len(rows) <= outputOpen}
	case r.Status == "yielded_to_background":
		return output(render.Cool("Moved to the background when you wrote", look), rows, look)
	case r.SessionID != "":
		head := "Running in the background"
		if r.Pid > 0 {
			head += fmt.Sprintf(" · pid %d", r.Pid)
		}
		return &toolsapp.Shown{Head: render.Cool(head, look)}
	}
	var parts []string
	code := 0
	if r.ExitCode != nil {
		code = *r.ExitCode
	}
	switch {
	case code == 0 && len(rows) == 0:
		parts = append(parts, render.Dim("No output", look))
	case code == 0:
		parts = append(parts, render.Dim(strs.Count(len(rows), "line"), look))
	case plain(r.ExitMeaning) != "":
		parts = append(parts, render.Warm(plain(r.ExitMeaning), look))
	default:
		parts = append(parts, render.Bad(fmt.Sprintf("Exit code %d", code), look))
	}
	if r.Cwd != "" {
		parts = append(parts, render.Dim("now in "+plain(fsx.Tilde(r.Cwd)), look))
	}
	if r.FullOutput != "" {
		// Show total character count when full output was spilled to disk
		chars := render.Dim(strs.Count(r.TotalChars, "character"), look)
		if code == 0 {
			parts[0] = chars
		} else {
			parts = append(parts, chars)
		}
	}
	shown := output(strings.Join(parts, render.Dim(" · ", look)), rows, look)
	var notes []string
	if r.Recreated != "" {
		notes = append(notes, "The sandbox was recreated while running, so prior files and processes may be gone")
	}
	shown.Rows = append(toolsapp.Notes(look, notes...), shown.Rows...)
	if r.FullOutput != "" {
		shown.Kept, shown.Open = []toolsapp.KeptText{{Path: r.FullOutput, From: len(shown.Rows) - len(rows), To: len(shown.Rows)}}, false
	}
	return shown
}

// Formats output rows, collapsing long outputs under the header and trailing non-blank line
func output(head string, rows []string, look theme.Theme) *toolsapp.Shown {
	shown := &toolsapp.Shown{Head: head, Rows: rows, Open: len(rows) <= outputOpen}
	if !shown.Open {
		shown.Folded = head + render.Dim(" · "+lastRow(rows), look)
	}
	return shown
}

// Returns the last non-blank trimmed row, or empty if all rows are blank
func lastRow(rows []string) string {
	for _, row := range slices.Backward(rows) {
		if row = strings.TrimSpace(row); row != "" {
			return row
		}
	}
	return ""
}

// Display label for a background process action, or "" for an unknown action
func actionLabel(action string) string {
	switch action {
	case "list":
		return "list"
	case "poll":
		return "check"
	case "log":
		return "read output"
	case "wait":
		return "wait"
	case "kill":
		return "stop"
	case "write":
		return "type"
	case "submit":
		return "answer"
	case "close":
		return "end input"
	case "handoff":
		return "hand over"
	}
	return ""
}

// Formats the summary line with the action label and target command or session ID
func processLine(call toolsapp.Call) string {
	var args struct {
		Action    string `json:"action"`
		SessionID any    `json:"session_id"`
	}
	if !call.Args(&args) {
		return ""
	}
	line := cmp.Or(actionLabel(args.Action), plain(args.Action))
	if args.Action == "list" {
		return line
	}
	// Decode only the command field to avoid copying full output
	var report struct {
		Command string `json:"command"`
	}
	if call.Decode(&report) && plain(report.Command) != "" {
		return line + " · " + plain(report.Command)
	}
	if args.SessionID != nil {
		line += " · " + plain(fmt.Sprint(args.SessionID))
	}
	return line
}

// Renders background process list results or single-process action status and output
func processResult(call toolsapp.Call, width int, look theme.Theme) *toolsapp.Shown {
	var listed struct {
		Processes []terminal.Report `json:"processes"`
	}
	var args struct {
		Action string `json:"action"`
	}
	call.Args(&args)
	if args.Action == "list" && call.Decode(&listed) {
		return roll(listed.Processes, look)
	}
	var report terminal.Report
	if !call.Decode(&report) {
		return toolsapp.Failure(call, look)
	}
	var rows []string
	for _, text := range []*string{report.Output, report.OutputPreview} {
		if text != nil {
			rows = toolsapp.Text(*text)
			break
		}
	}
	var head string
	switch report.Status {
	case "running":
		head = render.Cool("Running", look)
		if report.Uptime != nil {
			head = render.Cool("Running for "+strs.Rounded(time.Duration(*report.Uptime)*time.Second), look)
		}
	case "exited":
		head = exit(report.ExitCode, look)
	case "timeout":
		head = render.Warm("Still running after wait timeout", look)
	case "interrupted":
		head = render.Cool("Wait interrupted by your message", look)
	case "killed":
		head = render.Warm("Stopped", look)
	case "handed_off":
		head = render.Cool("Transferred to the parent agent", look)
	case "ok":
		head = render.Dim("Done", look)
		if report.BytesWritten != nil {
			head = render.Dim("Sent "+strs.Count(*report.BytesWritten, "character"), look)
		}
		if args.Action == "close" {
			head = render.Dim("Input closed", look)
		}
	default:
		head = render.Dim(strs.Capital(plain(strings.ReplaceAll(report.Status, "_", " "))), look)
	}
	if showing := plain(report.Showing); showing != "" && report.TotalLines != nil {
		head += render.Dim(fmt.Sprintf(" · %s of %d", showing, *report.TotalLines), look)
	}
	return output(head, rows, look)
}

// Formats the header for an exited process
func exit(code *int, look theme.Theme) string {
	switch {
	case code == nil:
		return render.Dim("Ended", look)
	case *code == 0:
		return render.Good("Exited 0", look)
	}
	return render.Bad(fmt.Sprintf("Exited %d", *code), look)
}

// Formats the process list rows with status glyphs and commands
func roll(reports []terminal.Report, look theme.Theme) *toolsapp.Shown {
	if len(reports) == 0 {
		return &toolsapp.Shown{Head: render.Dim("No background processes", look)}
	}
	running := 0
	// Align command text at space.Lead columns past the glyph column
	gap := strings.Repeat(" ", space.Lead-space.Mark)
	rows := make([]string, len(reports))
	for i, report := range reports {
		command := cmp.Or(plain(report.Command), "Background process")
		switch {
		case report.Status == "running":
			running++
			rows[i] = render.Cool(look.Glyphs.Bullet, look) + gap + command + render.Dim(" · running", look)
		case report.ExitCode != nil && *report.ExitCode != 0:
			rows[i] = render.Bad(look.Glyphs.Fail, look) + gap + command + render.Dim(fmt.Sprintf(" · exit code %d", *report.ExitCode), look)
		default:
			rows[i] = render.Good(look.Glyphs.Check, look) + gap + command + render.Dim(" · ended", look)
		}
	}
	head := strs.Count(len(reports), "process")
	if running > 0 {
		head += fmt.Sprintf(" · %d running", running)
	}
	return &toolsapp.Shown{Head: render.Dim(head, look), Rows: rows, Open: len(rows) <= outputOpen}
}
