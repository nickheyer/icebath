package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tool name referenced by the prompt section
const Name = "projects"

// Approval key for creating a project from a folder outside the session's working folder
const risk = "makes projects elsewhere"

// Registers the projects tool
type registrant struct {
	projects *projects.Projects
	// Unattended runner registry used to hide the tool in non-interactive runs
	runs *runner.Registry
	// Prompt registry whose scanner screens a new project's name and purpose, which go into every prompt of the project.
	prompts *prompt.Registry
}

func Register(registry *tools.Registry, host *projects.Projects, runs *runner.Registry, prompts *prompt.Registry) {
	registry.Register(registrant{projects: host, runs: runs, prompts: prompts})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    Name,
		Toolset: "projects",
		Title:   "Projects",
		About:   "Switch this session to a project or create a new project",
		Group:   "Files",
		Icon:    tools.IconRecord,
		Subject: "name",
		Risks:   []string{risk},
		Schema: tools.Schema("Projects are the user's named groups of folders on this computer, such as a repository and the repositories "+
			"always opened with it. This session is in a project while its folder is inside one of the project's folders. list shows the "+
			"projects, this session's project and the default project for new sessions. switch moves this session into the main folder for the "+
			"project given by name (a name, slug or id), or leaves it in place when it already works in one of that project's folders. "+
			"From the next call the file tools and commands work there when their execution environment can reach that folder, which is always "+
			"true on this computer, and from the next message the prompt shows the project. The switch result reports where they start. "+
			"create makes a project from a folder (this session's folder when path is omitted) and moves this session into it. A folder outside "+
			"this session's folder needs the user's approval. To work in another project, call switch: a cd in the terminal only changes the "+
			"starting folder for commands and file tools, and the session stays in its folder and its project.",
			[]string{"action"},
			map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "switch", "create"}, "description": "What to do."},
				"name": tools.Property("string", "For switch: the project's name, slug, or ID. "+
					"For create: a display name such as Payments."),
				"path": tools.Property("string", "For create: the project's main folder, as an absolute path or a path relative to this session's folder. "+
					"Default: this session's folder."),
				"description": tools.Property("string", "For create: what the project is for, in one sentence."),
			}),
		Handler: tools.Bind(r.handle),
		Returns: map[string]any{"anyOf": []any{tools.Shape(listed{}), tools.Shape(answer{})}},
		Check:   r.check,
		Lacks: func(*tools.Env) string {
			return "This tool changes a user's session. It isn't available in subagents, unattended runs or code editor sessions."
		},
		Effect: tools.Mutates,
		Search: tools.Rare,
		// A project made from a folder outside the session's folder waits for approval, so the handler reports when each action starts.
		Starts: true,
	}}
}

// Reports whether the session is interactive and manages its own working folder
func (r registrant) check(env *tools.Env) bool {
	return env.Delegated == nil && env.Platform != acp.Source &&
		!slices.ContainsFunc(r.runs.Sources(), func(source runner.Source) bool { return source.Name == env.Platform })
}

// Tool input arguments
type input struct {
	Action      string `json:"action"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

// Response payload for the list action
type listed struct {
	In       any     `json:"in"`
	Active   any     `json:"new_sessions_start_in"`
	Projects []entry `json:"projects"`
}

// Project entry returned by list
type entry struct {
	ID          string  `json:"id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Main        string  `json:"main_folder"`
	Folders     []place `json:"folders"`
	// True if this session is in one of the project's folders
	Here bool `json:"here"`
}

// Project folder entry, with the main folder listed first
type place struct {
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	// True if the folder is missing on disk
	Missing bool `json:"missing,omitempty"`
}

// Response payload for switch and create actions
type answer struct {
	Success bool   `json:"success"`
	ID      string `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Made    bool   `json:"made,omitempty"`
	Folder  string `json:"folder,omitempty"`
	Moved   bool   `json:"moved"`
	Said    string `json:"said"`
}

func (r registrant) handle(ctx context.Context, call *tools.Call, in input) (string, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	// Only create can wait for approval, when its folder lies outside the session's folder, so it reports its own start.
	if action != "create" {
		call.Starting(ctx)
	}
	switch action {
	case "list":
		return r.list(call)
	case "switch":
		return r.enter(ctx, call, in)
	case "create":
		return r.create(ctx, call, in)
	case "":
		return "", errors.New("action is required: list, switch or create.")
	}
	return "", errors.New("action must be list, switch or create.")
}

// Lists unarchived projects with folder status and active markers
func (r registrant) list(call *tools.Call) (string, error) {
	all, err := r.projects.List(false)
	if err != nil {
		return "", err
	}
	in, _ := r.projects.Of(call.Env.Cwd)
	active, _ := r.projects.Active(call.Env.Config)
	out := listed{In: strs.Nullable(in.Slug), Active: strs.Nullable(active.Slug), Projects: []entry{}}
	for _, project := range all {
		shown := entry{ID: project.ID, Slug: project.Slug, Name: project.Name, Description: project.Description, Main: project.Main(),
			Folders: []place{}, Here: project.ID == in.ID}
		for _, folder := range project.Folders {
			shown.Folders = append(shown.Folders, place{Path: folder.Path, Label: folder.Label, Missing: !fsx.IsDir(folder.Path)})
		}
		out.Projects = append(out.Projects, shown)
	}
	return tools.JSON(out), nil
}

// Switches the session to the named project's main folder
func (r registrant) enter(ctx context.Context, call *tools.Call, in input) (string, error) {
	if strings.TrimSpace(in.Name) == "" {
		return "", errors.New("name is required for switch: the project's name, slug or id.")
	}
	if call.SessionID == "" {
		return "", errors.New("switch requires an active session.")
	}
	project, err := r.projects.Get(in.Name)
	if err != nil {
		return "", err
	}
	if project.Archived {
		return "", fmt.Errorf("Project %s is archived. The user can restore it with /projects restore %s.", project.Name, project.Slug)
	}
	return r.moved(ctx, call, project, false)
}

// Creates a project after checking for prompt threats and requesting approval for external folders
func (r registrant) create(ctx context.Context, call *tools.Call, in input) (string, error) {
	if strings.TrimSpace(in.Name) == "" {
		return "", errors.New("name is required for create, such as Payments.")
	}
	if err := r.steers("The name", in.Name, "Give the project a plain name."); err != nil {
		return "", err
	}
	if err := r.steers("The purpose", in.Description, "Describe plainly what the project is for."); err != nil {
		return "", err
	}
	spec := projects.Spec{Name: in.Name, Description: in.Description, Folders: []string{whole(in.Path, call.Env.Cwd)}}
	if call.SessionID != "" {
		// Check approval on the resolved path so invalid paths fail first, and report the start once the folder is cleared
		spec.Allow = func(main string) error {
			if !within(main, call.Env.Cwd) {
				if err := approve(ctx, call, main); err != nil {
					return err
				}
			}
			call.Starting(ctx)
			return nil
		}
	} else {
		call.Starting(ctx)
	}
	made, err := r.projects.Create(ctx, spec)
	if taken, ok := errors.AsType[*projects.Taken](err); ok && !taken.Project.Archived {
		return "", fmt.Errorf("%s Call projects with action switch and name %s to work in it.", err.Error(), taken.Project.Slug)
	}
	if err != nil {
		return "", err
	}
	if call.SessionID == "" {
		return tools.JSON(answer{Success: true, ID: made.ID, Slug: made.Slug, Name: made.Name, Made: true,
			Said: fmt.Sprintf("Created project %s at %s (no active session to switch).", made.Name,
				fsx.Tilde(made.Main()))}), nil
	}
	return r.moved(ctx, call, made, true)
}

// steers rejects text that matches a prompt-injection pattern of the prompt registry's scanner.
func (r registrant) steers(what, text, remedy string) error {
	found := r.prompts.Threats(text, prompt.Context)
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("%s matches %s, a text pattern that could steer the agent. It goes into the prompt for every session in the project, "+
		"so no project was made. %s", what, found[0], remedy)
}

// Resolves path relative to cwd, defaulting to cwd when empty
func whole(path, cwd string) string {
	switch path = strings.TrimSpace(path); {
	case path == "":
		return cwd
	case !filepath.IsAbs(path) && !strings.HasPrefix(path, "~") && cwd != "":
		return filepath.Join(cwd, path)
	}
	return path
}

// Reports whether folder is cwd or inside cwd after resolving symlinks
func within(folder, cwd string) bool {
	return cwd != "" && fsx.Inside(folder, cwd)
}

// Requests user approval before creating a project outside the session's working folder
func approve(ctx context.Context, call *tools.Call, folder string) error {
	shown := fsx.Tilde(folder)
	unanswered := "Making a project from " + shown + ", outside this session's working folder, needs the user's approval, and nobody " +
		"can be asked here, so no project was made."
	if call.Env.Gate == nil {
		return errors.New(unanswered)
	}
	asked := "The agent wants to make a project from " + shown + ", outside this session's working folder, and move this session there."
	err := call.Env.Gate(ctx, tools.Gate{Key: risk, Description: asked, Target: shown, Unanswered: unanswered,
		Strict: call.Env.Config.GetString(toolsconfig.EditApproval) == toolsconfig.EditsWorkspace})
	if refusal, ok := errors.AsType[*tools.Refusal](err); ok && refusal.Outcome == "blocked" {
		return err
	}
	if err != nil {
		return fmt.Errorf("No project was made from %s. %w", shown, err)
	}
	return nil
}

// Moves the session into project and updates the call's working directory
func (r registrant) moved(ctx context.Context, call *tools.Call, project projects.Project, made bool) (string, error) {
	entered, err := r.projects.Enter(ctx, call.Env.Config, call.SessionID, project)
	switch {
	case err != nil && made:
		return "", fmt.Errorf("Created project %s, but could not switch session: %w", project.Name, err)
	case err != nil:
		return "", err
	}
	call.Env.Cwd = entered.Folder
	return tools.JSON(answer{Success: true, ID: project.ID, Slug: project.Slug, Name: project.Name, Made: made, Folder: entered.Folder,
		Moved: !entered.Stayed, Said: strings.Join(entered.Lines, " ")}), nil
}
