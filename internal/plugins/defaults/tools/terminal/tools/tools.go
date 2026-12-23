package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const toolset = "terminal"

// Tool names registered by the terminal plugin.
const (
	Terminal  = "terminal"
	Process   = "process_manage"
	CloseView = "close_terminal"
)

// Group the terminal tools are listed under.
const group = "Terminal"

type registrant struct {
	host      *terminal.Terminal
	approvals *approvals.Approvals
	skills    *skills.Registry
	config    *config.Config
	// Spill directories already pruned of expired files.
	pruned sync.Map
	tools  *tools.Registry
	hooks  *hooks.Hooks
	// Local start directory per call argument map pointer, consumed by Worked.
	started sync.Map
}

func Register(registry *tools.Registry, cfg *config.Config, host *terminal.Terminal, checks *approvals.Approvals, catalog *skills.Registry,
	points *hooks.Hooks) {
	registry.Register(&registrant{host: host, config: cfg, approvals: checks, skills: catalog, tools: registry, hooks: points})
	// Registers the skill sealer on tool starts/completions, lock-record updates, and background command exits.
	seal := skills.NewSealer(catalog, host.Jobs)
	registry.Register(seal)
	catalog.Register(seal)
	host.Register(exits{seal})
	// Point truncated background process notifications to process_manage.
	host.Logging(Process)
}

// describeCommand is the consent card for a command on the user's computer: what kind of run, where, its first line, and the whole
// command in the detail.
func describeCommand(args map[string]any) (string, string) {
	command, _ := args["command"].(string)
	verb := "Run a command"
	if background, _ := args["background"].(bool); background {
		verb = "Start a background command"
	}
	if workdir, _ := args["workdir"].(string); workdir != "" {
		verb += " in " + workdir
	}
	first, _, _ := strings.Cut(strings.TrimSpace(command), "\n")
	return verb + ": " + first, command
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:           Terminal,
			Toolset:        toolset,
			Title:          "Shell",
			About:          "Run a command in the terminal",
			Group:          group,
			Icon:           tools.IconShell,
			Subject:        "command",
			ViewKind:       tools.ViewTerminal,
			Risks:          append(detect.Kinds(), detect.RemoteKinds()...),
			Schema:         r.terminalSchema(r.config),
			Dynamic:        r.sessionSchema,
			Fit:            fit,
			Sandboxed:      true,
			Handler:        r.terminal,
			Returns:        tools.Shape(result{}),
			Check:          func(env *tools.Env) bool { return r.host.CheckFor(env) == nil },
			Lacks:          r.lacks,
			MaxResultChars: 100_000,
			Effect:         tools.Mutates,
			Fallible:       true,
			Exits:          true,
			Search:         tools.Listed,
			Basic:          true,
			Runs:           tools.RunsCommands,
			Prepare:        r.prepare,
			Worked:         r.worked,
			Summary:        commandSummary,
			// A command can run on the user's own computer, after they approve what it runs.
			Device: &tools.DeviceUse{Describe: describeCommand},
			// The handler asks for approval, so it reports when the command starts.
			Starts: true,
			Shell:  shell,
			// code is redirected to execute_code by parse; notify_on_complete and watch_patterns are read by parse.
			Accepts: []string{"code", "notify_on_complete", "watch_patterns"},
			// Truncate long output inside the JSON envelope while preserving exit code and status fields.
			Preview: tools.Preview{Long: true, Bodies: []string{"output", "stdout", "stderr"},
				Scalars: []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}},
		},
		{
			Name:      Process,
			Toolset:   toolset,
			Title:     "Processes",
			About:     "Check on, answer or stop commands running in the background",
			Group:     group,
			Icon:      tools.IconOutput,
			Subject:   "session_id",
			ViewKind:  tools.ViewTerminal,
			Schema:    processSchema(),
			Sandboxed: true,
			Handler:   r.process,
			Returns:   processReturns(),
			Effect:    tools.Mutates,
			Fallible:  true,
			Polls:     true,
			Search:    tools.Rare,
			// Writes stdin to background processes including shells, so classify alongside code-execution tools.
			Runs:    tools.RunsCode,
			Shell:   r.typing,
			Summary: processSummary,
			// Text sent to a process waits for its approval, so the handler reports when the call starts.
			Starts: true,
		},
		{
			Name:      CloseView,
			Toolset:   toolset,
			Title:     "Close Process View",
			About:     "Stop showing a background process's live output",
			Group:     group,
			Icon:      tools.IconOutput,
			Subject:   "process_id",
			ViewKind:  tools.ViewTerminal,
			Schema:    closeViewSchema(),
			Sandboxed: true,
			Handler:   r.closeView,
			Returns:   tools.Shape(terminal.Report{}),
			// Offered only while a client follows a background process of the profile, since there is no view to close otherwise, and
			// from the moment one does.
			Check:  func(env *tools.Env) bool { return r.host.Jobs.Shown(env.Config) },
			Joins:  true,
			Effect: tools.MayChange,
			Search: tools.Rare,
			// closeView answers a missing process_id itself.
			Guides: []string{"process_id"},
		},
	}
}

// shell reports the command a terminal call runs and the working folder it names.
func shell(call *tools.Call) (string, string, bool) {
	text, _ := call.Args["command"].(string)
	workdir, _ := call.Args["workdir"].(string)
	return text, workdir, true
}

// typing reports input text and working directory for local process_manage calls that send stdin (write, submit, close).
// Other actions return ok=false.
func (r *registrant) typing(call *tools.Call) (string, string, bool) {
	action, _ := call.Args["action"].(string)
	if action != "write" && action != "submit" && action != "close" {
		return "", "", false
	}
	id := ""
	if raw, ok := call.Args["session_id"]; ok && raw != nil {
		id = fmt.Sprint(raw)
	}
	j := r.host.Jobs.Get(call.Env.Config, call.SessionID, id)
	if j == nil || j.Exited() {
		return "", "", false
	}
	data, _ := call.Args["data"].(string)
	return data, j.Cwd, true
}

// summaryChars caps compact summary lines below the truncation threshold.
const summaryChars = 199

// exitCode extracts the exit_code field even from truncated JSON result text, compiled on first use.
var exitCode = lazyRegexp(`"exit_code"\s*:\s*(-?\d+)`)

// commandSummary builds a single-line summary of a terminal call with exit code, line count, and last non-empty output line on failure.
func commandSummary(args map[string]any, content string, _, lines int) string {
	code := "?"
	if m := exitCode().FindStringSubmatch(content); m != nil {
		code = m[1]
	}
	// Count lines from the wrapped JSON output field.
	var payload map[string]any
	_ = json.Unmarshal([]byte(content), &payload)
	var output []string
	if wrapped, ok := payload["output"].(string); ok {
		output = splitLines(wrapped)
		lines = len(output)
	}
	noun := "lines"
	if lines == 1 {
		noun = "line"
	}
	ran := fmt.Sprintf("[terminal] ran `%s` -> exit %s, %d %s output", tools.SummaryClip(oneLine(tools.SummaryText(args, "command", "")), 80, 77),
		code, lines, noun)
	last := ""
	for i := len(output) - 1; i >= 0 && last == ""; i-- {
		last = strings.TrimSpace(output[i])
	}
	room := min(120, summaryChars-utf8.RuneCountInString(ran)-utf8.RuneCountInString(" | last: "))
	if code != "?" && code != "0" && last != "" && room >= 20 {
		ran += " | last: " + strs.Head(last, room)
	}
	return ran
}

// processSummary builds a single-line summary for a process_manage call.
func processSummary(args map[string]any, content string, _, _ int) string {
	var payload map[string]any
	_ = json.Unmarshal([]byte(content), &payload)
	tail := tools.SummaryFailure(content)
	if tail == "" {
		if code, ok := payload["exit_code"].(float64); ok && code != 0 && payload["completion_reason"] != "killed" {
			tail = " FAILED: exit code " + strconv.Itoa(int(code))
		}
	}
	return "[process] " + tools.SummaryText(args, "action", "?") + " session=" + tools.SummaryText(args, "session_id", "?") + tail
}

// splitLines splits text on Unicode line boundaries matching Python's str.splitlines.
func splitLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', 0x2028, 0x2029:
			lines = append(lines, text[start:i])
			start = i + size
		case '\r':
			lines = append(lines, text[start:i])
			if strings.HasPrefix(text[i+size:], "\n") {
				size++
			}
			start = i + size
		}
		i += size
	}
	if start < len(text) {
		lines = append(lines, text[start:])
	}
	return lines
}

// oneLine joins lines of text with spaces.
func oneLine(text string) string {
	return strings.Join(splitLines(text), " ")
}

// Linger waits for background processes with completion notifications to finish before ending a session.
func (r *registrant) Linger(ctx context.Context, _ *tools.Env, session string, deadline time.Time) (bool, bool) {
	waited, running := r.host.Jobs.Linger(ctx, session, deadline)
	return len(waited) > 0, len(running) > 0
}

// Settled reports whether a queued notice with key no longer needs delivery because the agent already read the results it reports.
func (r *registrant) Settled(key string) bool {
	return r.host.Jobs.Settled(key)
}

// floorGrace lets a tool's own timeout fire before the generic call deadline, so its result carries the partial output it collected.
const floorGrace = 5 * time.Second

// Floor returns the shortest call deadline a call may get: a process_manage wait blocks for its requested window, clamped by the
// terminal timeout, or that timeout when none was requested, so the generic tool deadline must clear that window instead of cutting the
// wait short. It returns 0 for calls that declare no window.
func (r *registrant) Floor(name string, env *tools.Env, args map[string]any) time.Duration {
	if name != Process || env == nil || env.Config == nil {
		return 0
	}
	if action, _ := args["action"].(string); action != "wait" {
		return 0
	}
	window := env.Config.GetDuration(terminalconfig.Timeout)
	if requested := number(args, "timeout"); requested != nil {
		if *requested <= 0 {
			return 0
		}
		window = min(window, time.Duration(*requested)*time.Second)
	}
	return window + floorGrace
}

// deliver returns the async notification callback for env, or nil if unsupported.
func deliver(env *tools.Env) terminal.Deliver {
	return env.Notify
}

// lacks reports why the configured terminal backend is unavailable.
func (r *registrant) lacks(env *tools.Env) string {
	if err := r.host.CheckFor(env); err != nil {
		return err.Error()
	}
	return ""
}

// processReturns is the shape of a process_manage result: the report on one background process (terminal.Report, which also holds the
// handoff action's fields), or every background process of the session under processes for the list action.
func processReturns() map[string]any {
	shape := tools.Shape(terminal.Report{})
	properties, _ := shape["properties"].(map[string]any)
	properties["processes"] = map[string]any{"type": "array", "items": tools.Shape(terminal.Report{}),
		"description": "Every background process the session may act on, for the list action."}
	return shape
}

// Groups registers the Terminal settings group.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title: group,
		Order: 20,
		Link: &tools.GroupLink{
			ConfigSection: terminalconfig.Key,
			Label:         "Sandbox",
			Guidance:      "Manage terminal and sandbox settings in /sandbox.",
			SlashCommand:  "sandbox",
		},
	}}
}
