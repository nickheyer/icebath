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

	verifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the tool that runs a project's recipe
const Project = "verify_project"

// Longest a run of the tool may take: every step at its own limit, then the wait for the app to answer
const projectTimeout = 30 * time.Minute

// The tool that has the agent build, test and start a project the way Verify in the app does
func (r *registrant) project() tools.Def {
	return tools.Def{
		Name:    Project,
		Toolset: verifyconfig.Toolset,
		Title:   "Verify",
		About:   "Build, test and start a project to check that it works",
		Group:   verifyconfig.Group,
		Icon:    tools.IconShell,
		Subject: "path",
		Schema: tools.Schema("Works out how the project in a folder is set up, built, tested and started, or reads its saved recipe in "+
			".icebath/environment.json, then runs the bootstrap, build and test steps, starts the app in the background, waits until it "+
			"answers and stops it. A run that passes records verification evidence for the workspace. Use it after changing a project to "+
			"check the change end to end. For one quick test command, run that command in the terminal instead. Returns the recipe and how "+
			"each step went as JSON.", []string{}, map[string]any{
			"path": tools.Property("string", "Folder of the project, the working directory when empty"),
			"phases": map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": Steps},
				"description": "Steps to run, every one when empty"},
			"skip_start":    tools.Property("boolean", "Run the steps without starting the app"),
			"detect_only":   tools.Property("boolean", "Only return the recipe, running nothing"),
			"save":          tools.Property("boolean", "Save the recipe as .icebath/environment.json in the project"),
			"port":          tools.Property("integer", "Port to ask the started app on, in place of the one the recipe names"),
			"timeout":       tools.Property("number", "Longest one command of a step may take, in seconds"),
			"ready_timeout": tools.Property("number", "Longest wait for the started app to answer, in seconds"),
		}),
		Handler:  r.verify,
		Check:    func(env *tools.Env) bool { return r.lacks(env) == "" },
		Lacks:    r.lacks,
		Effect:   tools.MayChange,
		Fallible: true,
		Timeout:  projectTimeout,
		// The turn that changed code asks for it by name before it ends
		Search: tools.Listed,
		// It runs the build, test and start commands of a recipe the agent may write, so it goes with the terminal
		Runs: tools.RunsCode,
	}
}

// Whether the session is offered the tool: it can run there, the profile did not turn it off, and it is not held back with the terminal
func (r *registrant) offered(env *tools.Env) bool {
	return r.lacks(env) == "" && !slices.Contains(env.Config.GetStringSlice(toolsconfig.Disabled), Project) && !r.tools.Withholds(env, Project)
}

// What the tool lacks to run: its steps run on this machine, so a session whose commands run in a sandbox or on another machine never
// reaches past it through them
func (r *registrant) lacks(env *tools.Env) string {
	backend, err := r.terminal.Configured(env.Config)
	switch {
	case err != nil:
		return terminal.RedactError(err.Error())
	case backend.Remote || backend.Container:
		return "It needs the terminal to run on this computer."
	}
	return ""
}

func (r *registrant) verify(ctx context.Context, call *tools.Call) string {
	env := call.Env
	o := Defaults()
	path, _ := call.Args["path"].(string)
	// A path the agent names, or none, is of the working directory of the session's commands, the folder they last ended in else the
	// session's, as the file tools read one; never of the server's own
	if path = fsx.ExpandHome(strings.TrimSpace(path)); !filepath.IsAbs(path) {
		base := cmp.Or(r.terminal.Folder(env.Config, call.SessionID), env.Cwd)
		if base == "" {
			return tools.ErrorResult(errors.New("This session works in no folder, so name the folder of the project by its whole path."))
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
	// The recipe's commands are the model's to choose through the project's files, so each goes past the approvals as a command of the
	// terminal does, and the recipe is saved only where a file tool may write
	var notes []string
	// What the person reads of a command the approvals refused, in place of the refusal the model reads
	held := ""
	o.Allow = func(command string) error {
		if env.Command == nil {
			return errors.New("Command not run: no approval system can check it in this session.")
		}
		verdict := env.Command(ctx, command, false)
		if refusal := verdict.Refusal; refusal != nil {
			held = "Nothing ran, as “" + strs.Clip(strs.Line(command), 80) + "” was not allowed."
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
	report, err := Run(ctx, Env{Config: env.Config, Ledger: r.ledger, Terminal: r.terminal, Session: call.SessionID}, path, o)
	switch {
	case err != nil && held != "":
		return tools.JSON(map[string]any{"error": tools.BoundError(err.Error()), "user_summary": held})
	case err != nil:
		return tools.ErrorResult(err)
	}
	return tools.JSON(answer(report, notes))
}

// What the tool answers of a report: the recipe and where it came from, the file it was saved to, how each step went, and how the
// approvals let its commands through
func answer(report *Report, notes []string) any {
	source := "detected"
	if report.Manifest {
		source = "manifest"
	}
	out := struct {
		Root     string          `json:"root"`
		Source   string          `json:"source"`
		Saved    string          `json:"saved,omitempty"`
		Recipe   *recipes.Recipe `json:"recipe"`
		OK       bool            `json:"ok"`
		Result   *recipes.Result `json:"result,omitempty"`
		Note     string          `json:"note,omitempty"`
		Approval string          `json:"approval,omitempty"`
	}{Root: report.Root, Source: source, Saved: report.Saved, Recipe: report.Recipe, OK: report.OK(), Result: report.Result,
		Approval: strings.Join(notes, " ")}
	if !report.OK() {
		out.Note = fmt.Sprintf("Not every step passed. Read the outputTail of %s, repair the code, and run it again.", failed(report.Result))
	}
	return out
}

// Steps of a result that did not pass, in words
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
