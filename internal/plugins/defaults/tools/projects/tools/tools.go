package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the tool, which the prompt section offers when the session has it
const Name = "projects"

// Kind of action the tool asks approval for, offered in the approvals allowlist: making a project of a folder outside the one the session
// works in, which moves the session there, so the files it changes there count as its own and the programs of that folder's worktree are
// trusted to run as the files are checked
const risk = "makes projects elsewhere"

// The tool that lists the projects, moves the session a user works in into one, and makes one of a folder
type registrant struct {
	projects *projects.Projects
	// What starts sessions nobody types into, whose sessions work in the folder their feature chose and do without the tool
	runs *runner.Registry
}

func Register(registry *tools.Registry, host *projects.Projects, runs *runner.Registry) {
	registry.Register(registrant{projects: host, runs: runs})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    Name,
		Toolset: "projects",
		Title:   "Projects",
		About:   "Move this session into a project, or make one",
		Group:   "Files",
		Icon:    tools.IconRecord,
		Subject: "name",
		Risks:   []string{risk},
		Schema: tools.Schema("Projects are the user's named groups of folders on this computer, such as a repository and the repositories "+
			"always opened with it. This session is in a project while its folder is inside one of the project's folders. list shows the "+
			"projects, this session's project and the default project for new sessions. switch moves this session into the main folder for the "+
			"project given by name (a name, slug or id), or leaves it in place when it already works in one of that project's folders. "+
			"From the next call the file tools and commands work there when their execution environment can reach that folder, which is always "+
			"true on this computer, and from the next message the prompt shows the project. The switch result says where they start. "+
			"create makes a project from a folder (this session's folder when path is omitted) and moves this session into it. A folder outside "+
			"this session's folder needs the user's approval. To work in another project, call switch: a cd in the terminal only changes the "+
			"starting folder for commands and file tools, and the session stays in its folder and its project.",
			[]string{"action"},
			map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "switch", "create"}, "description": "What to do."},
				"name": tools.Property("string", "For switch: the project's name, slug or id. "+
					"For create: the name a user reads, such as Payments."),
				"path": tools.Property("string", "For create: the project's main folder, as an absolute path or a path relative to this session's folder. "+
					"Default: this session's folder."),
				"description": tools.Property("string", "For create: what the project is for, in one sentence."),
			}),
		Handler: tools.Bind(r.handle),
		Check:   r.check,
		Lacks: func(*tools.Env) string {
			return "It moves a session a user works in, so subagents, runs nobody types into and code editor sessions do without it."
		},
		Effect: tools.Mutates,
		Search: tools.Rare,
	}}
}

// Whether the session is one a user works in: not a subagent, which works for the session of its parent, not a run, whose session works
// in the folder its feature chose, such as the worktree of a task or the folder of a job, and not a code editor's, which names the folder of
// its session itself
func (r registrant) check(env *tools.Env) bool {
	return env.Delegated == nil && env.Platform != acp.Source &&
		!slices.ContainsFunc(r.runs.Sources(), func(source runner.Source) bool { return source.Name == env.Platform })
}

// Arguments of a call
type input struct {
	Action      string `json:"action"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

// What list answers: the project this session is in and the one new sessions of the profile start in, by their slugs or null, and every
// project not archived
type listed struct {
	In       any     `json:"in"`
	Active   any     `json:"new_sessions_start_in"`
	Projects []entry `json:"projects"`
}

// A project as list shows it
type entry struct {
	ID          string  `json:"id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Main        string  `json:"main_folder"`
	Folders     []place `json:"folders"`
	// This session works in one of its folders
	Here bool `json:"here"`
}

// A folder of a project as list shows it, the main one first
type place struct {
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	// Gone from this computer, so no session can move into it
	Missing bool `json:"missing,omitempty"`
}

// What switch and create answer: the project, whether create made it, the folder this session works in now, whether it left another for it
// and what moving it did, in a user's words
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
	switch strings.ToLower(strings.TrimSpace(in.Action)) {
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

// Every project not archived with its folders, marking the one this session works in, and the one new sessions of the profile start in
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

// Moves this session into the main folder of the project the call names by its name, slug or id
func (r registrant) enter(ctx context.Context, call *tools.Call, in input) (string, error) {
	if strings.TrimSpace(in.Name) == "" {
		return "", errors.New("name is required for switch: the project's name, slug or id.")
	}
	if call.SessionID == "" {
		return "", errors.New("switch moves the session it is called from, and this call comes from none.")
	}
	project, err := r.projects.Get(in.Name)
	if err != nil {
		return "", err
	}
	if project.Archived {
		return "", fmt.Errorf("The project %s is archived, so this session can't move into it. The user brings it back with /projects "+
			"restore %s.", project.Title(), project.Slug)
	}
	return r.moved(ctx, call, project, false)
}

// Makes a project of the folder the call names, this session's own when it names none, and moves this session into it. A name or what the
// project is for that reads like instructions to the agent is refused, as the prompt of every session in the project carries them. A folder
// outside the one the session works in is made a project only once the user allows it, asked once the host checked the folder and before
// anything is made
func (r registrant) create(ctx context.Context, call *tools.Call, in input) (string, error) {
	if strings.TrimSpace(in.Name) == "" {
		return "", errors.New("name is required for create: the name a user reads, such as Payments.")
	}
	if err := steers("The name", in.Name, "Give the project a plain name."); err != nil {
		return "", err
	}
	if err := steers("The purpose", in.Description, "Say plainly what the project is for."); err != nil {
		return "", err
	}
	spec := projects.Spec{Name: in.Name, Description: in.Description, Folders: []string{whole(in.Path, call.Env.Cwd)}}
	if call.SessionID != "" {
		// The main folder is asked about as the host keeps it, its links resolved and every check of it made, so a folder the host refuses
		// asks nothing. One inside the folder the session works in takes the session nowhere it did not work already
		spec.Allow = func(main string) error {
			if within(main, call.Env.Cwd) {
				return nil
			}
			return approve(ctx, call, main)
		}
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
			Said: fmt.Sprintf("Made the project %s from %s. This call does not come from a session, so no session moved into it.", made.Title(),
				fsx.Tilde(made.Main()))}), nil
	}
	return r.moved(ctx, call, made, true)
}

// Refusal of a text of a new project that matches a pattern of text that could steer the agent, such as an instruction to ignore its
// rules, which the prompt of every session in the project would carry. nil for plain text
func steers(what, text, remedy string) error {
	found := prompt.Threats(text, prompt.Context)
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("%s matches %s, a text pattern that could steer the agent. It goes into the prompt for every session in the project, "+
		"so no project was made. %s", what, found[0], remedy)
}

// Folder the path names: a relative path joined to the folder the session works in, the folder the session works in for no path. A whole
// path, or one starting with ~, which the host writes out for the home folder of the user it names, as it is
func whole(path, cwd string) string {
	switch path = strings.TrimSpace(path); {
	case path == "":
		return cwd
	case !filepath.IsAbs(path) && !strings.HasPrefix(path, "~") && cwd != "":
		return filepath.Join(cwd, path)
	}
	return path
}

// Whether the folder is the one the session works in or lies inside it, both with their links resolved, so a project of it takes the
// session nowhere it did not work already
func within(folder, cwd string) bool {
	return cwd != "" && fsx.Inside(folder, cwd)
}

// Asks the user to let a project be made of a folder outside the one the session works in, which the session then moves into and counts as
// its own: every time, with no answer that lasts, where the session asks before changing a file outside its folder, as the file tools ask
// there, since the move would let every later change in that folder through unasked. Otherwise as the approvals decide, an answer that
// lasts letting it through. An error the model reads when it may not, nothing made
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

// Moves this session into the project, and has the calls after this one in the turn work in the folder the session works in then: what
// switch and create answer, made for a project create made first, with the host's words of where the session's commands start
func (r registrant) moved(ctx context.Context, call *tools.Call, project projects.Project, made bool) (string, error) {
	entered, err := r.projects.Enter(ctx, call.Env.Config, call.SessionID, project)
	switch {
	case err != nil && made:
		return "", fmt.Errorf("Made the project %s, but this session did not move into it: %w", project.Title(), err)
	case err != nil:
		return "", err
	}
	call.Env.Cwd = entered.Folder
	return tools.JSON(answer{Success: true, ID: project.ID, Slug: project.Slug, Name: project.Name, Made: made, Folder: entered.Folder,
		Moved: !entered.Stayed, Said: strings.Join(entered.Lines, " ")}), nil
}
