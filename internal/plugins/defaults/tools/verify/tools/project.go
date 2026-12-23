package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Project is the verify_project tool name.
const Project = "verify_project"

// projectTimeout caps the total duration of a verify_project call.
const projectTimeout = 30 * time.Minute

// project returns the verify_project tool definition.
func (r *registrant) project() tools.Def {
	return tools.Def{
		Name:     Project,
		Toolset:  verifyconfig.Toolset,
		Title:    "Verify",
		About:    "Build, test and start a project to check that it works",
		Group:    verifyconfig.Group,
		Icon:     tools.IconShell,
		Subject:  "path",
		ViewKind: tools.ViewTerminal,
		Schema: tools.Schema("Detects how the project in a folder is set up, built, tested, and started (or reads its saved recipe in "+
			".icebath/environment.json), then runs the bootstrap, build, and test steps, starts the app in the background, waits until it "+
			"responds, and stops it. A passing run records verification evidence for the workspace. Use it after changing a project to "+
			"check the change end to end. For one quick test command, run that command in the terminal instead. Returns the recipe and step "+
			"results as JSON.", []string{}, map[string]any{
			"path": tools.Property("string", "Project folder (default: the working directory)"),
			"phases": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": Steps()},
				"description": "Steps to run (default: all)"},
			"skip_start":    tools.Property("boolean", "Run the steps without starting the app"),
			"detect_only":   tools.Property("boolean", "Only return the recipe without running anything"),
			"save":          tools.Property("boolean", "Save the recipe as .icebath/environment.json in the project"),
			"port":          tools.Property("integer", "Port for requests to the started app, overriding the recipe's port"),
			"timeout":       tools.Property("number", "Time limit per step command, in seconds"),
			"ready_timeout": tools.Property("number", "Maximum wait time for the started app to respond, in seconds"),
		}),
		Handler:  r.verify,
		Returns:  tools.Shape(verified{}),
		Check:    func(env *tools.Env) bool { return r.lacks(env) == "" },
		Lacks:    r.lacks,
		Effect:   tools.MayChange,
		Fallible: true,
		Timeout:  projectTimeout,
		// Referenced by name in verification nudges.
		Search: tools.Listed,
		// Recipe commands wait for command approval, so the handler reports when the run starts.
		Starts: true,
		// Runs shell commands from recipes, so it follows terminal permissions.
		Runs: tools.RunsCode,
		// Recipe commands can modify any project file, so snapshot the project and attribute changes to the call.
		Shell: recipe,
	}
}

// recipe reports the project folder a verify_project call runs its recipe in, "" for the session's folder.
func recipe(call *tools.Call) (string, string, bool) {
	path, _ := call.Args["path"].(string)
	return "verify " + cmp.Or(strings.TrimSpace(path), "."), path, true
}

// offered reports whether verify_project is available, enabled, and permitted in env.
func (r *registrant) offered(env *tools.Env) bool {
	return r.lacks(env) == "" && !slices.Contains(env.Config.GetStringSlice(toolsconfig.Disabled), Project) && !r.tools.Withholds(env, Project)
}

// lacks returns the reason verify_project cannot run in env, or "" if local execution is available.
func (r *registrant) lacks(env *tools.Env) string {
	backend, err := r.terminal.Configured(env.Config)
	switch {
	case err != nil:
		return terminal.RedactError(err.Error())
	case backend.Remote || backend.Container:
		return "Requires a local terminal backend."
	}
	return ""
}

func (r *registrant) verify(ctx context.Context, call *tools.Call) string {
	env := call.Env
	o := Defaults()
	path, _ := call.Args["path"].(string)
	// Resolve relative or empty paths against the session's terminal directory rather than the server process cwd.
	if path = fsx.ExpandHome(strings.TrimSpace(path)); !filepath.IsAbs(path) {
		base := cmp.Or(r.terminal.Folder(env.Config, call.SessionID), env.Cwd)
		if base == "" {
			return tools.ErrorResult(errors.New("This session does not have a working directory. Provide an absolute project path."))
		}
		path = filepath.Join(base, path)
	}
	if phases, ok := call.Args["phases"].([]any); ok {
		for _, phase := range phases {
			name, _ := phase.(string)
			o.Phases = append(o.Phases, name)
		}
	}
	o.SkipStart, _ = call.Args["skip_start"].(bool)
	o.DetectOnly, _ = call.Args["detect_only"].(bool)
	o.Save, _ = call.Args["save"].(bool)
	if port, ok := call.Args["port"].(float64); ok {
		o.Port = int(port)
	}
	if seconds, ok := call.Args["timeout"].(float64); ok && seconds > 0 {
		o.Timeout = time.Duration(seconds * float64(time.Second))
	}
	if seconds, ok := call.Args["ready_timeout"].(float64); ok && seconds > 0 {
		o.ReadyTimeout = time.Duration(seconds * float64(time.Second))
	}
	// Gate recipe commands through command approvals and manifest writes through file write permissions.
	var notes []string
	// User-facing summary when command approval rejects a recipe command.
	held := ""
	o.Allow = func(command string) error {
		if env.Command == nil {
			return errors.New("Command not run: no command approval handler is configured for this session.")
		}
		// Checks the lifecycle guard before approval rules so project recipes cannot stop, restart, or uninstall icebath directly or via scripts.
		if env.Lifecycle != nil {
			if refusal := env.Lifecycle(command, fsx.Resolved(path)); refusal != "" {
				held = "Nothing ran because “" + strs.Line(command) + "” is not allowed: it would stop or restart icebath, or it runs an unreadable script."
				return errors.New(refusal)
			}
		}
		// Recipe commands run as fresh local processes without carried session shell state.
		verdict := env.Command(ctx, command, fsx.Resolved(path), false, "")
		if refusal := verdict.Refusal; refusal != nil {
			held = "Nothing ran, because “" + strs.Line(command) + "” was not allowed."
			if refusal.Summary != "" {
				held += " " + strs.Full(refusal.Summary)
			}
			return errors.New(refusal.Message)
		}
		if verdict.User && env.Yield != nil {
			env.Yield()
		}
		if verdict.Note != "" {
			notes = append(notes, verdict.Note)
		}
		return nil
	}
	o.Unwritable = func(path string) string { return r.tools.Unwritable(env.Config, path) }
	// Prompt for user approval before saving a recipe inside .icebath because files there influence agent behavior.
	o.Approve = func(manifest string) error {
		risk, noun := r.tools.Approval(env.Config, manifest)
		if risk == "" {
			return nil
		}
		unanswered := "Could not save the recipe. Writing the " + noun + " " + manifest + " requires interactive user approval, which is " +
			"unavailable here. Run the checks without save, or ask the user to save the recipe."
		if env.Gate == nil {
			return errors.New(unanswered)
		}
		err := env.Gate(ctx, tools.Gate{Key: risk, Description: "Save the verify recipe to " + manifest + ".", Target: "Write to " + manifest,
			Strict: true, Unanswered: unanswered})
		if refusal, ok := errors.AsType[*tools.Refusal](err); ok {
			held = "Nothing was saved or run because writing " + manifest + " was not allowed."
			if refusal.Summary != "" {
				held += " " + strs.Full(refusal.Summary)
			}
			return errors.New(refusal.Message)
		}
		if err != nil {
			return fmt.Errorf("Could not save the recipe. Failed to request approval to write %s: %s", manifest, strs.Full(err.Error()))
		}
		return nil
	}
	o.Start = func() { call.Starting(ctx) }
	report, err := Run(ctx, Env{Config: env.Config, Ledger: r.ledger, Terminal: r.terminal, Session: call.SessionID}, path, o)
	switch {
	case err != nil && held != "":
		return tools.JSON(map[string]any{"error": tools.BoundError(err.Error()), "user_summary": held})
	case err != nil:
		return tools.ErrorResult(err)
	}
	return tools.JSON(answer(report, notes))
}

// verified is the result of verify_project: the project root, where its recipe came from, the recipe and what running it did.
type verified struct {
	Root     string          `json:"root"`
	Source   string          `json:"source"`
	Saved    string          `json:"saved,omitempty"`
	Recipe   *recipes.Recipe `json:"recipe"`
	OK       bool            `json:"ok"`
	Result   *recipes.Result `json:"result,omitempty"`
	Note     string          `json:"note,omitempty"`
	Approval string          `json:"approval,omitempty"`
}

// answer formats a Run report and approval notes as the JSON tool response.
func answer(report *Report, notes []string) verified {
	source := "detected"
	if report.Manifest {
		source = "manifest"
	}
	out := verified{Root: report.Root, Source: source, Saved: report.Saved, Recipe: report.Recipe, OK: report.OK(), Result: report.Result,
		Approval: strings.Join(notes, " ")}
	if !report.OK() {
		out.Note = fmt.Sprintf("Not every step passed. Read the outputTail for %s, repair the code, and run it again.", failed(report.Result))
	}
	return out
}

// failed joins failed phase names with commas.
func failed(result *recipes.Result) string {
	var names []string
	for _, p := range result.Phases {
		if !p.OK() {
			names = append(names, p.Phase)
		}
	}
	if r := result.Readiness; r != nil && !r.Ready {
		names = append(names, "start")
	}
	if len(names) == 0 {
		return "the steps"
	}
	return strings.Join(names, ", ")
}
