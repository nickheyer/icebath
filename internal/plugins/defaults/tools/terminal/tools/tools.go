package tools

import (
	"context"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/approvals/detect"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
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
}

func Register(registry *tools.Registry, cfg *config.Config, host *terminal.Terminal, checks *approvals.Approvals, catalog *skills.Registry,
	points *hooks.Hooks) {
	registry.Register(&registrant{host: host, config: cfg, approvals: checks, skills: catalog, tools: registry, hooks: points})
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
			// The door to running what the agent writes: tools that run code are offered only beside it
			Runs: tools.RunsCommands,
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
			Runs: tools.RunsCode,
		},
	}
}

// Waits for the session's background processes that notify on completion, so a one-shot session answers their ends before it ends
func (r *registrant) Linger(ctx context.Context, _ *tools.Env, session string, deadline time.Time) (bool, bool) {
	waited, running := r.host.Jobs.Linger(ctx, session, deadline)
	return len(waited) > 0, len(running) > 0
}

// Where a background process's notices go, nil where nothing can reach the session later
func deliver(env *tools.Env) terminal.Deliver {
	if env.Notify == nil {
		return nil
	}
	return func(text, title string) error { return env.Notify(tools.Notice{Text: text, Title: title}) }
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
