package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	codeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/codeexec/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name is the registered execute_code tool name.
const Name = "execute_code"

const description = "The agent wants to run a Python script, which can start programs and change files without the checks that commands get. " +
	"Your answer counts for this run only."

type registrant struct {
	// Registry used to dispatch nested tool calls with approvals and guards.
	registry *tools.Registry
	host     *terminal.Terminal
	packages *packages.Packages
	// Approval checker for script contents.
	approvals *approvals.Approvals
	// Profile config used to format schema limits.
	config  *config.Config
	kernels kernels
	remotes remotes
	// Closed on registrant shutdown to stop the background reaper.
	closed chan struct{}
}

func Register(registry *tools.Registry, stores *sessions.Registry, cfg *config.Config, host *terminal.Terminal, pm *packages.Packages,
	checks *approvals.Approvals) {
	r := &registrant{registry: registry, host: host, packages: pm, approvals: checks, config: cfg, closed: make(chan struct{}),
		kernels: kernels{held: map[key]*localKernel{}}, remotes: remotes{held: map[remoteKey]*remoteKernel{}}}
	registry.Register(r)
	stores.OnRelease(func(_ context.Context, session string) { r.release(session) })
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:     Name,
		Toolset:  "code_execution",
		Title:    "Python",
		About:    "Run a Python script that calls other tools",
		Group:    "Code execution",
		Icon:     tools.IconShell,
		Subject:  "code",
		ViewKind: tools.ViewTerminal,
		Schema:   r.schema(nil),
		Dynamic:  r.schema,
		// The handler redirects a shell command sent as command to terminal and explains a missing code argument itself.
		Accepts: []string{"command"},
		Guides:  []string{"code"},
		// Scripts run in the session's terminal environment, so a hosted agent's code stays in its sandbox.
		Sandboxed: true,
		Handler:   r.execute,
		Returns:   tools.Shape(result{}),
		Check:     func(env *tools.Env) bool { return r.host.CheckFor(env) == nil },
		Lacks: func(env *tools.Env) string {
			if err := r.host.CheckFor(env); err != nil {
				return err.Error()
			}
			return ""
		},
		MaxResultChars: 100_000,
		Effect:         tools.Mutates,
		Fallible:       true,
		// Per-execution timeout is enforced by the configured setting.
		Timeout: -1,
		Search:  tools.Listed,
		// Scripts can run arbitrary programs bypassing command approvals.
		Runs: tools.RunsCode,
		// A script can change any file, so the session's project is snapshotted and its changes attributed to the call.
		Shell: script,
		// The handler asks for approval to run a script on this computer, so it reports when the script starts.
		Starts: true,
		// Scripts invoke other tools directly, so script-only turns do not consume a step.
		Stepless: true,
		// Execution count and duration change on every call.
		Volatile: []string{"duration_seconds", "kernel.execution_count"},
		// Keep status and exit scalars visible while truncating long output bodies.
		Preview: tools.Preview{Long: true, Bodies: []string{"output", "stdout", "stderr"},
			Scalars: []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}},
		Summary: scriptSummary,
	}}
}

// script reports the code an execute_code call runs, in the session's folder.
func script(call *tools.Call) (string, string, bool) {
	code, _ := call.Args["code"].(string)
	return code, "", true
}

// scriptSummary formats a one-line summary for pruned execute_code results.
func scriptSummary(args map[string]any, _ string, _, lines int) string {
	preview := strings.ReplaceAll(strs.Clip(tools.SummaryText(args, "code", ""), 60), "\n", " ")
	return fmt.Sprintf("[execute_code] `%s` (%d lines output)", preview, lines)
}

// owner returns the kernel ownership key, scoping subagent kernels to their parent.
func owner(call *tools.Call) string {
	if child := call.Env.Delegated; child != nil && child.Parent != "" {
		return child.Parent + childQualifier + call.SessionID
	}
	return call.SessionID
}

// childQualifier separates parent and child session IDs in owner keys.
const childQualifier = "::child::"

// release shuts down all local and remote kernels owned by session.
func (r *registrant) release(session string) {
	if session == "" {
		return
	}
	owns := func(owner string) bool {
		return owner == session || strings.HasSuffix(owner, childQualifier+session) || strings.HasPrefix(owner, session+childQualifier)
	}
	r.kernels.shutdown(owns)
	r.remotes.shutdown(owns)
}

// Close stops the reaper and shuts down all active kernels.
func (r *registrant) Close() error {
	close(r.closed)
	r.kernels.shutdown(nil)
	r.remotes.shutdown(nil)
	return nil
}

// allowed returns the subset of sandboxTools offered to the session.
func (r *registrant) allowed(env *tools.Env) []string {
	var out []string
	for _, def := range r.registry.Offered(env) {
		if slices.Contains(sandboxTools, def.Name) {
			out = append(out, def.Name)
		}
	}
	return out
}

// schema builds the tool schema dynamically from the session's offered tools and profile settings.
func (r *registrant) schema(env *tools.Env) map[string]any {
	cfg, set := r.config, sandboxTools
	if env != nil {
		cfg, set = env.Config, r.allowed(env)
	}
	var lines []string
	for _, doc := range docs {
		if slices.Contains(set, doc.name) {
			lines = append(lines, doc.doc)
		}
	}
	var examples []string
	for _, name := range []string{"web_search", "terminal"} {
		if slices.Contains(set, name) {
			examples = append(examples, name)
		}
	}
	if len(examples) == 0 {
		sorted := slices.Sorted(slices.Values(set))
		examples = sorted[:min(2, len(sorted))]
	}
	imports := "..."
	if len(examples) > 0 {
		imports = strings.Join(examples, ", ") + ", ..."
	}
	folder := "Scripts run in the session's working directory. Interpreter: the project's activated venv/conda python when one is active " +
		"(VIRTUAL_ENV/CONDA_PREFIX, as terminal() uses), otherwise Icebath's own python (the common case: stdlib plus Icebath's deps, so check " +
		"`import x` before relying on project packages)."
	if mode(cfg) == codeconfig.Strict {
		folder = "Scripts run in their own temp dir, not the session's CWD, so pass absolute paths for any file that lives outside the session's " +
			"working directory, or use terminal()/read_file() to reach it."
	}
	text := "Run Python that calls Icebath tools programmatically. Use when you need 3+ tool calls with logic between them: filtering/reducing " +
		"large outputs before they enter context, branching, or loops (N pages/files, retry on failure). Use normal tool calls for single calls, " +
		"results you must reason over in full, or anything needing user interaction.\n\n" +
		"Calls run in a persistent session kernel: variables, imports, and loaded data survive across execute_code calls, so build on earlier work " +
		"instead of re-loading it. A timed-out or interrupted call loses that state.\n\n" +
		"Available via `from icebath_tools import ...`:\n\n" + strings.Join(lines, "\n") + "\n\n" +
		fmt.Sprintf("Limits: %s timeout, max %d tool calls per call. ", limit(cfg.GetDuration(codeconfig.Timeout)), cfg.GetInt(codeconfig.MaxToolCalls)) +
		"Stdout over 50KB shows head/tail inline, and the FULL text is auto-saved to a file with its path included in the result.\n\n" + folder + "\n\n" +
		"Helpers require imports: `from icebath_tools import json_parse, shell_quote, retry`. json_parse(text) is a tolerant json.loads for terminal() " +
		"output, shell_quote(s) is shlex.quote for dynamic shell args, and retry(fn, max_attempts=3, delay=2) retries with exponential backoff."
	return tools.Schema(text, []string{"code"}, map[string]any{
		"code": tools.Property("string", "Python code to execute. Import tools with `from icebath_tools import "+imports+"` and print your final "+
			"result to stdout."),
		"reset": tools.Property("boolean", "Discard the kernel's persistent state and start fresh before running this code."),
	})
}

// limit formats a duration as N-minute or N-second for schema text.
func limit(length time.Duration) string {
	seconds := int(length.Round(time.Second) / time.Second)
	if seconds > 0 && seconds%60 == 0 {
		return fmt.Sprintf("%d-minute", seconds/60)
	}
	return fmt.Sprintf("%d-second", seconds)
}

// execute validates arguments, checks approvals, and runs Python in a local or remote kernel.
func (r *registrant) execute(ctx context.Context, call *tools.Call) string {
	_, hasCode := call.Args["code"]
	if _, hasCommand := call.Args["command"]; !hasCode && hasCommand {
		log.Warn().Msg("execute_code received 'command' instead of the required 'code' argument")
		return tools.ErrorResult(errors.New("execute_code received a 'command' parameter, but it requires Python source in 'code'. Use " +
			"terminal(command=...) for shell commands. For Python, retry as execute_code(code=...)."))
	}
	code, isText := call.Args["code"].(string)
	if raw := call.Args["code"]; raw != nil && !isText {
		return tools.ErrorResult(fmt.Errorf("execute_code received %s in 'code', but it requires Python source as a string. Retry as "+
			"execute_code(code=\"...\").", kind(raw)))
	}
	reset, _ := call.Args["reset"].(bool)
	if strings.TrimSpace(code) == "" {
		return tools.ErrorResult(errors.New("No code provided. execute_code requires a non-empty 'code' parameter containing Python source. To run " +
			"shell commands, use terminal(command=...) instead."))
	}
	cfg := call.Env.Config
	if refusal := r.approvals.Script(cfg, code); refusal != "" {
		return tools.ErrorResult(errors.New(refusal))
	}
	backend, err := r.host.Configured(cfg)
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("execute_code refused: %s (the profile's terminal policy is unresolved, so fix the profile's settings and retry)", err))
	}
	if !backend.Isolated && call.Env.Gate != nil {
		err := call.Env.Gate(ctx, tools.Gate{Key: "execute_code", Description: description, Target: "Python script:\n" + code,
			Reviewed: "execute_code <<'PY'\n" + code + "\nPY", Code: true,
			Subject: "execute_code runs arbitrary local Python (including subprocess calls that bypass shell-string approval checks)"})
		if refusal, ok := errors.AsType[*tools.Refusal](err); ok {
			return failed(cmp.Or(refusal.Message, "execute_code blocked by approval guard."), 0, 0, refusal.Summary)
		}
		if err != nil {
			return failed(err.Error(), 0, 0, "")
		}
	}
	set := r.allowed(call.Env)
	if len(set) == 0 {
		set = slices.Clone(sandboxTools)
	}
	c := cellRun{set: set, timeout: cfg.GetDuration(codeconfig.Timeout), maxCalls: cfg.GetInt(codeconfig.MaxToolCalls),
		reset: reset}
	// A hosted agent's code runs only in its own sandbox's kernel, never in a kernel on this computer.
	if _, hosted := terminal.Hosted(cfg); hosted || backend.Remote || backend.Container {
		lease, err := r.host.Acquire(ctx, cfg, call.SessionID, call.Env.Cwd)
		if err != nil {
			return failed(terminal.RedactError(err.Error()), 0, 0, "")
		}
		defer lease.Release()
		call.Starting(ctx)
		return r.remote(ctx, call, lease, code, c)
	}
	env := r.host.SessionEnv(cfg, call.SessionID)
	if key, ok := terminal.PathKey(env); ok {
		env[key] = r.packages.Path(env[key])
	}
	if c.python, err = r.python(ctx, cfg, env); err != nil {
		return failed(err.Error(), 0, 0, "")
	}
	c.cwd, c.missing = r.folder(call, "")
	call.Starting(ctx)
	return r.local(ctx, call, code, c)
}

// kind returns a readable type name for an invalid code argument.
func kind(v any) string {
	switch v.(type) {
	case bool:
		return "a boolean"
	case float64:
		return "a number"
	case []any:
		return "a list"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// Groups registers the Code execution tool group and settings section.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Code execution", Sections: []string{codeconfig.Key}, Order: 60}}
}
