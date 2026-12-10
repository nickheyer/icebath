package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const toolset = "terminal"

// Names of the terminal tools, which the views in a window name too
const (
	Terminal = "terminal"
	Process  = "process_manage"
)

// Heading the Tools screen lists the terminal tools under
const group = "Terminal"

type registrant struct {
	host *terminal.Terminal
	// Approvals and command guards every tool shares
	approvals *approvals.Approvals
	// Skills of the session, whose locks the terminal honours
	skills *skills.Registry
	// Settings of the profile in use, which the schemas quote limits from
	config *config.Config
	// Spill folders already pruned of old files
	pruned sync.Map
	// Tools of every plugin, whose registrants keeping verification evidence hear of each command run in the foreground
	tools *tools.Registry
	// Hook points whose transform_terminal_output hooks may replace a command's output before the model reads it
	hooks *hooks.Hooks
	// Folder each command that ran on this machine started in, by the identity of its call's arguments, until Worked takes it
	started sync.Map
}

func Register(registry *tools.Registry, cfg *config.Config, host *terminal.Terminal, checks *approvals.Approvals, catalog *skills.Registry,
	points *hooks.Hooks) {
	registry.Register(&registrant{host: host, config: cfg, approvals: checks, skills: catalog, tools: registry, hooks: points})
	// A background process whose notice cut its output points the agent at the log action of this plugin's process tool
	host.Logging(Process)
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
			Risks:          append(detect.Kinds(), detect.RemoteKinds()...),
			Schema:         r.terminalSchema(r.config),
			Dynamic:        r.sessionSchema,
			Handler:        r.terminal,
			Check:          func(env *tools.Env) bool { return r.host.CheckFor(env) == nil },
			Lacks:          r.lacks,
			MaxResultChars: 100_000,
			// A command that exits non zero is ordinary output, and one that succeeds is progress
			Effect:   tools.Mutates,
			Fallible: true,
			Search:   tools.Listed,
			// Works with no skill, so the skills index names it as a first resort
			Basic: true,
			// The door to running what the agent writes: tools that run code are offered only beside it
			Runs:    tools.RunsCommands,
			Prepare: r.prepare,
			Worked:  r.worked,
			Summary: commandSummary,
			// A command's output is long text: a cut keeps the result's JSON object with the output cut short and the exit code and status
			Preview: tools.Preview{Long: true, Bodies: []string{"output", "stdout", "stderr"},
				Scalars: []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}},
		},
		{
			Name:    Process,
			Toolset: toolset,
			Title:   "Processes",
			About:   "Check on, answer or stop commands running in the background",
			Group:   group,
			Icon:    tools.IconOutput,
			Subject: "session_id",
			Schema:  processSchema,
			Handler: r.process,
			// Polled for a process's output and state, so repeating it is no sign of being stuck
			Effect:   tools.Mutates,
			Fallible: true,
			Polls:    true,
			Search:   tools.Rare,
			// It writes into the input of programs running in the background, a shell among them, so it goes with the terminal
			Runs:    tools.RunsCode,
			Summary: processSummary,
		},
	}
}

// Most characters of the line a pruned result is kept as, under the shortest result a prune cuts down so no later prune cuts the line
const summaryChars = 199

// The exit code a command's result gives, read in its text so a result cut short still gives it
var exitCode = regexp.MustCompile(`"exit_code"\s*:\s*(-?\d+)`)

// Line a pruned result of a command is kept as: the command, its exit code and how many lines it printed, and the last line that says
// anything when it failed
func commandSummary(args map[string]any, content string, _, lines int) string {
	code := "?"
	if m := exitCode.FindStringSubmatch(content); m != nil {
		code = m[1]
	}
	// Lines are counted on the output the JSON object wraps, and a failed command keeps its last line that says anything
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

// Line a pruned result of a background process call is kept as: the action and the process, and how it failed when it did, a process
// that exited with a code other than 0 failing unless it was killed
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

// Lines of a text as Python's str.splitlines cuts them: at every line boundary it knows, a boundary at the end making no empty line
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

// Text on one line: its lines joined by spaces
func oneLine(text string) string {
	return strings.Join(splitLines(text), " ")
}

// Waits for the session's background processes that notify on completion, so a one-shot session answers their ends before it ends
func (r *registrant) Linger(ctx context.Context, _ *tools.Env, session string, deadline time.Time) (bool, bool) {
	waited, running := r.host.Jobs.Linger(ctx, session, deadline)
	return len(waited) > 0, len(running) > 0
}

// Where a background process's notices go, each whole, nil where nothing can reach the session later
func deliver(env *tools.Env) terminal.Deliver {
	return env.Notify
}

// What the terminal tools lack to run: the reason the profile's terminal backend can't run
func (r *registrant) lacks(env *tools.Env) string {
	if err := r.host.CheckFor(env); err != nil {
		return err.Error()
	}
	return ""
}

// The group of the terminal tools, whose options are the area of where commands run
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: group, Area: terminalconfig.Key, Order: 20}}
}
