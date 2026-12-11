package server

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Dispatches /projects commands for sessions and the UI
type Verbs struct {
	config   *config.Config
	projects *projects.Projects
	sessions *sessions.Registry
}

// Caller context for a /projects command
type From struct {
	Profile, Session string
	// Base folder for relative paths (defaults to the session's folder)
	Cwd string
	// Restricts the caller to read-only subcommands
	Limited bool
	// Restricts folder additions to paths inside the session's working folder
	Chat bool
}

// Command output text and optional updated session folder
type Answer struct {
	Text, Folder string
}

// Help text for /projects
const guide = "**/projects**: organize session folders into named projects.\n" +
	"\n" +
	"  `list [--all]`                List projects, including the active and default projects\n" +
	"  `show <project>`              Show project details\n" +
	"  `create <name> [folder]...`     Create a project and switch to it (defaults to the session's folder)\n" +
	"  `switch <project>`            Switch this session to the project's main folder\n" +
	"  `use <project>|none`          Set the default project for new sessions and switch this session\n" +
	"  `rename <project> <name>`     Rename a project\n" +
	"  `describe <project> [text]`   Set or clear the description\n" +
	"  `icon <project> [mark]`       Set or clear the icon\n" +
	"  `add <project> <folder>`      Add a folder (supports --label L and --main)\n" +
	"  `remove <project> <folder>`   Remove a folder from the project without deleting it\n" +
	"  `main <project> <folder>`     Set the main folder\n" +
	"  `label <project> <folder> [label]`  Set or clear a folder label\n" +
	"  `bind <project> <board>`      Assign new board tasks to the project\n" +
	"  `unbind <board>`              Remove the project default for new board tasks\n" +
	"  `archive <project>`           Hide a project and stop matching its folders\n" +
	"  `restore <project>`           Restore an archived project\n" +
	"  `delete <project>`            Permanently delete an archived project\n" +
	"\n" +
	"Identify projects by name, slug or ID. Use /projects help <command> for syntax."

// Returns the /projects help text
func (v *Verbs) Help() string {
	return guide
}

// Defines a /projects subcommand
type verb struct {
	name    string
	aliases []string
	usage   string
	// Space-separated boolean flags and value options
	flags, values string
	// Allows restricted chat callers to run this subcommand
	reads bool
	run   func(c *call) (Answer, error)
}

// Parsed invocation state for a /projects subcommand
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	verb verb
	slash.Given
}

// Parses and executes a /projects command line
func (v *Verbs) Run(ctx context.Context, from From, line string) (Answer, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return Answer{}, err
	}
	if len(words) == 0 || slash.Helping(words[0].Text) {
		if len(words) < 2 {
			return Answer{Text: guide}, nil
		}
		return v.synopsis(words[1].Text)
	}
	found, ok := v.find(words[0].Text)
	if !ok {
		return Answer{}, unknown(words[0].Text)
	}
	rest := words[1:]
	if slash.Asked(rest, 0) {
		return Answer{Text: found.synopsis()}, nil
	}
	if from.Limited && !found.reads {
		return Answer{}, fmt.Errorf("Only the command admins may run /projects %s here. You may run /projects list and /projects show.",
			found.name)
	}
	cfg, err := v.config.Of(strings.TrimSpace(from.Profile))
	if err != nil {
		return Answer{}, err
	}
	given, err := slash.Parse("projects", found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values}, line, rest)
	if err != nil {
		return Answer{}, err
	}
	return found.run(&call{ctx: ctx, from: from, cfg: cfg, verb: found, Given: given})
}

// Returns usage help for a subcommand or the full command list
func (v *Verbs) synopsis(word string) (Answer, error) {
	if slash.Helping(word) {
		return Answer{Text: guide}, nil
	}
	found, ok := v.find(word)
	if !ok {
		return Answer{}, unknown(word)
	}
	return Answer{Text: found.synopsis()}, nil
}

// Returns an error for an unrecognized subcommand
func unknown(word string) error {
	return fmt.Errorf("Unknown /projects command %s. Run /projects help for available commands.", strs.Typed(word))
}

// Finds a subcommand by name or alias
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// Returns the usage line for a subcommand
func (spec verb) synopsis() string {
	return "Usage: /projects " + spec.usage
}

// Joins remaining arguments into a single line or returns a usage error
func (c *call) named(why string) (string, error) {
	if text := strs.Line(strings.Join(c.Words, " ")); text != "" {
		return text, nil
	}
	return "", c.Wrong(why)
}

// Looks up session id in cfg's profile, returning nil when id is empty
func (v *Verbs) session(ctx context.Context, cfg *config.Config, id string) (*sessionsv1.Session, error) {
	if id == "" {
		return nil, nil
	}
	store, err := v.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no session %s on the %s profile. Your sessions are in /sessions.",
			id, cfg.Profile()))
	}
	return session, nil
}

// Returns the working folder for the caller's session, or empty
func (v *Verbs) folder(ctx context.Context, cfg *config.Config, from From) (string, error) {
	session, err := v.session(ctx, cfg, from.Session)
	return session.GetDirectory(), err
}

// Handles /cd to show or change the session's working folder
func (v *Verbs) Cd(ctx context.Context, from From, text string) (string, error) {
	cfg, err := v.config.Of(strings.TrimSpace(from.Profile))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		folder, err := v.folder(ctx, cfg, from)
		switch {
		case err != nil:
			return "", err
		case folder == "":
			return "This session has no working folder. Provide a path, such as /cd ~/code/site.", nil
		}
		return "Current working folder: " + fsx.Tilde(folder) + ".", nil
	}
	moved, err := v.projects.Move(ctx, cfg, from.Session, expanded(strings.TrimSpace(text)), from.Chat)
	if err != nil {
		return "", err
	}
	return strings.Join(slices.DeleteFunc(moved.Lines, func(line string) bool { return line == "" }), "\n"), nil
}

// Moves session id into project's main folder unless archived or externally managed
func (v *Verbs) enter(ctx context.Context, cfg *config.Config, id string, project projects.Project) (projects.Entered, error) {
	if project.Archived {
		return projects.Entered{}, shelved(project, "sessions cannot move into it")
	}
	session, err := v.session(ctx, cfg, id)
	if err != nil {
		return projects.Entered{}, err
	}
	if in, ok := v.projects.Of(session.GetDirectory()); ok && in.ID == project.ID {
		return v.projects.Enter(ctx, cfg, id, project)
	}
	switch {
	case sessions.Surface(session) == acp.Source:
		return projects.Entered{}, fmt.Errorf("An editor manages this session's working folder, so it stays in %s. "+
			"Open %s in the editor to work in project %s.", fsx.Tilde(session.GetDirectory()), fsx.Tilde(project.Main()),
			project.Title())
	case session.GetSource() == sessions.SourceSubagent:
		return projects.Entered{}, fmt.Errorf("This subagent session uses its parent's folder (%s). "+
			"Move the parent session into %s instead.", fsx.Tilde(session.GetDirectory()), project.Title())
	}
	return v.projects.Enter(ctx, cfg, id, project)
}

// Returns the base folder for resolving relative paths
func (v *Verbs) base(c *call) (string, error) {
	if c.from.Cwd != "" {
		return c.from.Cwd, nil
	}
	return v.folder(c.ctx, c.cfg, c.from)
}

// Resolves text against base, expanding ~ and cleaning absolute paths
func whole(base, text string) string {
	path := expanded(strings.TrimSpace(text))
	if !filepath.IsAbs(path) && base != "" {
		path = filepath.Join(base, path)
	}
	if filepath.IsAbs(path) {
		path = filepath.Clean(path)
	}
	return path
}

// Expands a leading ~ or ~user prefix in text
func expanded(text string) string {
	name, ok := strings.CutPrefix(text, "~")
	if !ok || name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) {
		return fsx.ExpandHome(text)
	}
	rest := ""
	if at := strings.IndexFunc(name, func(r rune) bool { return r == '/' || r == filepath.Separator }); at >= 0 {
		name, rest = name[:at], name[at:]
	}
	if account, err := user.Lookup(name); err == nil && account.HomeDir != "" {
		return account.HomeDir + rest
	}
	return text
}

// Resolves a folder argument and enforces session boundary checks for chat callers
func (v *Verbs) path(c *call, text string, brings bool) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("Provide an absolute folder path, such as ~/code/site.")
	}
	base, err := v.base(c)
	if err != nil {
		return "", err
	}
	path := whole(base, text)
	switch {
	case !filepath.IsAbs(path):
		return "", errors.New("Provide an absolute folder path, such as ~/code/site.")
	case !c.from.Chat || !brings:
		return path, nil
	case base == "":
		return "", errors.New("This session has no working folder, so /projects can't add local folders from it. Pick " +
			"the folder on the Projects screen in the terminal app.")
	}
	if real := fsx.Resolved(path); !fsx.Within(real, fsx.Resolved(base)) {
		named := fsx.Tilde(path)
		if real != path {
			named += ", which resolves to " + fsx.Tilde(real) + ","
		}
		return "", fmt.Errorf("From a session, /projects can only add folders inside the session's working folder, %s, and %s "+
			"is outside it. Pick the folder on the Projects screen in the terminal app.", fsx.Tilde(base), named)
	}
	return path, nil
}

// Reports whether word looks like a bare name instead of a path
func bare(word string) bool {
	return !strings.ContainsAny(word, "/"+string(filepath.Separator)) && !strings.HasPrefix(word, "~") && !strings.HasPrefix(word, ".")
}

// Extracts a user-facing message from err, stripping Connect status prefixes
func reason(err error) string {
	if failure, ok := err.(*connect.Error); ok {
		return failure.Message()
	}
	return err.Error()
}

// Formats the underlying cause of a secondary step failure as a sentence
func beyond(err error) string {
	if cause := errors.Unwrap(err); cause != nil {
		err = cause
	}
	return strs.Full(reason(err))
}

// Formats session-move result lines and returns the new folder if moved
func moved(entered projects.Entered, err error) ([]string, string) {
	switch {
	case err != nil:
		return []string{"Could not move this session into the project. " + strs.Full(reason(err))}, ""
	case entered.Stayed:
		return slices.Clone(entered.Lines), ""
	}
	return slices.Clone(entered.Lines), entered.Folder
}

// Moves the caller's session into project and returns status lines
func (v *Verbs) entering(c *call, project projects.Project) ([]string, string) {
	entered, err := v.enter(c.ctx, c.cfg, c.from.Session, project)
	return moved(entered, err)
}

// Formats an error when updating the profile's default project fails
func unused(profile string, err error) string {
	return fmt.Sprintf("New sessions on the %s profile still start in the same folder. %s", profile, strs.Full(reason(err)))
}

// Returns a notice when the project's main folder is missing on disk
func gone(project projects.Project) string {
	if fsx.IsDir(project.Main()) {
		return ""
	}
	return fmt.Sprintf("Its main folder %s is missing from this computer, so new sessions start in your home folder until it returns.",
		fsx.Tilde(project.Main()))
}

// Returns an error explaining that an archived project must be restored first
func shelved(project projects.Project, what string) error {
	return fmt.Errorf("Project %s is archived, so %s. Restore it with /projects restore %s.", project.Title(), what, project.Slug)
}

// Formats side-effect notices after archiving a project
func archival(done projects.Archived, err error) []string {
	var said []string
	switch len(done.Boards) {
	case 0:
	case 1:
		said = append(said, fmt.Sprintf("Unbound board %s.", done.Boards[0]))
	default:
		said = append(said, fmt.Sprintf("Unbound boards %s.", strs.And(done.Boards)))
	}
	if len(done.Profiles) > 0 {
		noun := "profile"
		if len(done.Profiles) > 1 {
			noun = "profiles"
		}
		said = append(said, fmt.Sprintf("New sessions on the %s %s start in the home folder again.", strs.And(done.Profiles), noun))
	}
	if err != nil {
		said = append(said, strs.Full(reason(err)))
	}
	return said
}

// Looks up a task board by slug, falling back to an unbound placeholder
func (v *Verbs) board(text string) (projects.Board, bool) {
	text = strings.TrimSpace(text)
	boards, _ := v.projects.Hooks().Boards()
	for _, board := range boards {
		if strings.EqualFold(board.Slug, text) {
			return board, true
		}
	}
	return projects.Board{Slug: text}, false
}

// Returns the title for project id, falling back to id
func (v *Verbs) title(id string) string {
	project, err := v.projects.Get(id)
	if err != nil {
		return id
	}
	return project.Title()
}

// Reports whether project id no longer exists
func (v *Verbs) deleted(id string) bool {
	_, err := v.projects.Get(id)
	_, ok := errors.AsType[*projects.Unknown](err)
	return ok
}

// Formats a project folder for display with its label and missing status
func held(folder projects.Folder) string {
	text := fsx.Tilde(folder.Path)
	if folder.Label != "" {
		text += " (" + folder.Label + ")"
	}
	if !fsx.IsDir(folder.Path) {
		text += " (missing from this computer)"
	}
	return text
}

// Returns the ordered list of /projects subcommands
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--all]", flags: "all", reads: true, run: v.list},
		{name: "show", usage: "show <project>", reads: true, run: v.show},
		{name: "create", usage: "create <name> [folder]... [--slug S] [--about T] [--icon I] [--color C] [--board B] [--use]", flags: "use",
			values: "slug about icon color board", run: v.create},
		{name: "switch", usage: "switch <project>", run: v.move},
		{name: "use", usage: "use <project>|none", run: v.use},
		{name: "rename", usage: "rename <project> <name>...", run: v.rename},
		{name: "describe", usage: "describe <project> [text]...", run: v.describe},
		{name: "icon", usage: "icon <project> [mark]", run: v.icon},
		{name: "color", usage: "color <project> [color]", run: v.color},
		{name: "add", usage: "add <project> <folder> [--label L] [--main]", flags: "main", values: "label", run: v.add},
		{name: "remove", aliases: []string{"rm"}, usage: "remove <project> <folder>", run: v.remove},
		{name: "main", usage: "main <project> <folder>", run: v.main},
		{name: "label", usage: "label <project> <folder> [label]...", run: v.label},
		{name: "bind", usage: "bind <project> <board>", run: v.bind},
		{name: "unbind", usage: "unbind <board>", run: v.unbind},
		{name: "archive", usage: "archive <project>", run: v.archive},
		{name: "restore", usage: "restore <project>", run: v.restore},
		{name: "delete", usage: "delete <project>", run: v.drop},
	}
}

// Lists projects with their default and active markers
func (v *Verbs) list(c *call) (Answer, error) {
	if len(c.Words) > 0 {
		return Answer{}, c.Wrong(fmt.Sprintf("/projects list only accepts --all, not %s.", strs.Typed(c.Words[0])))
	}
	kept, err := v.projects.List(c.Has("all"))
	if err != nil {
		return Answer{}, err
	}
	if len(kept) == 0 {
		if every, err := v.projects.List(true); err == nil && len(every) > 0 {
			return Answer{Text: "All projects are archived. Run /projects list --all to view them."}, nil
		}
		return Answer{Text: "No projects yet."}, nil
	}
	folder, err := v.folder(c.ctx, c.cfg, c.from)
	if err != nil {
		return Answer{}, err
	}
	here, in := v.projects.Of(folder)
	active, working := v.projects.Active(c.cfg)
	lines := make([]string, 0, len(kept)+2)
	for _, project := range kept {
		line := fmt.Sprintf("- **%s** (`%s`): %s", project.Title(), project.Slug, fsx.Tilde(project.Main()))
		missing := !fsx.IsDir(project.Main())
		if missing {
			line += " (missing from this computer)"
		}
		if more := len(project.Folders) - 1; more > 0 {
			line += " and " + strs.Count(more, "more folder")
		}
		if project.Archived {
			line += " · archived"
		}
		switch {
		case working && project.ID == active.ID && missing:
			line += " · new sessions start in home until main folder returns"
		case working && project.ID == active.ID:
			line += " · new sessions start here"
		}
		if in && project.ID == here.ID {
			line += " · this session works here"
		}
		lines = append(lines, line)
	}
	if !working {
		lines = append(lines, "", "New sessions start in your home folder. Run /projects use <project> to change the default.")
	}
	return Answer{Text: strings.Join(lines, "\n")}, nil
}

// Shows full details for a single project
func (v *Verbs) show(c *call) (Answer, error) {
	text, err := c.named("Provide a project name, slug, or ID to show.")
	if err != nil {
		return Answer{}, err
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	folder, err := v.folder(c.ctx, c.cfg, c.from)
	if err != nil {
		return Answer{}, err
	}
	head := fmt.Sprintf("**%s** (`%s`, %s)", project.Title(), project.Slug, project.ID)
	if project.Archived {
		head += " · archived"
	}
	lines := []string{head}
	if project.Description != "" {
		lines = append(lines, "Purpose: "+project.Description)
	}
	for i, kept := range project.Folders {
		switch i {
		case 0:
			lines = append(lines, "Main folder: "+held(kept))
		case 1:
			lines = append(lines, "Other folders:", "  "+held(kept))
		default:
			lines = append(lines, "  "+held(kept))
		}
	}
	boards, err := v.projects.Boards(project.ID)
	if len(boards) > 0 {
		slugs := make([]string, 0, len(boards))
		for _, board := range boards {
			slugs = append(slugs, board.Slug)
		}
		lines = append(lines, "Boards: "+strings.Join(slugs, ", "))
	}
	if err != nil {
		lines = append(lines, "Some task boards could not be read, so this list of bound boards may be incomplete. "+
			strs.Full(reason(err)))
	}
	if active, ok := v.projects.Active(c.cfg); ok && active.ID == project.ID {
		if fsx.IsDir(project.Main()) {
			lines = append(lines, fmt.Sprintf("New sessions on the %s profile start here.", c.cfg.Profile()))
		} else {
			lines = append(lines, fmt.Sprintf("New sessions on the %s profile will use this project once its main folder returns, "+
				"and your home folder until then.", c.cfg.Profile()))
		}
	}
	if in, ok := v.projects.Of(folder); ok && in.ID == project.ID {
		lines = append(lines, fmt.Sprintf("Current session folder: %s.", fsx.Tilde(folder)))
	}
	lines = append(lines, "Created "+project.Created.Local().Format("2006-01-02")+".")
	return Answer{Text: strings.Join(lines, "\n")}, nil
}

// Creates a project from the given folders and optionally sets it active
func (v *Verbs) create(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Provide a project name, such as /projects create Payments ~/Work/payments.")
	}
	var folders []string
	for _, word := range c.Words[1:] {
		path, err := v.path(c, word, true)
		if err != nil {
			return Answer{}, err
		}
		if bare(word) && !fsx.IsDir(path) {
			return Answer{}, c.Wrong(fmt.Sprintf("Folder %s does not exist on this computer. Quote multi-word names, such as "+
				"/projects create \"Card payments\" ~/Work/payments.", fsx.Tilde(path)))
		}
		folders = append(folders, path)
	}
	if len(folders) == 0 {
		base, err := v.base(c)
		if err != nil {
			return Answer{}, err
		}
		if base == "" {
			return Answer{}, errors.New("Provide a folder for the project, such as /projects create Payments ~/Work/payments.")
		}
		folders = append(folders, base)
	}
	board := c.Value("board")
	made, err := v.projects.Create(c.ctx, projects.Spec{Name: c.Words[0], Slug: c.Value("slug"), Description: c.Value("about"),
		Icon: c.Value("icon"), Color: c.Value("color"), Folders: folders, Board: board})
	if made.ID == "" {
		return Answer{}, err
	}
	first := fmt.Sprintf("Created project **%s** (`%s`) at %s", made.Title(), made.Slug, fsx.Tilde(made.Main()))
	if more := len(made.Folders) - 1; more > 0 {
		first += " and " + strs.Count(more, "more folder")
	}
	lines := []string{first + "."}
	if c.Has("use") {
		if err := v.projects.Use(c.cfg, made.ID); err != nil {
			lines = append(lines, unused(c.cfg.Profile(), err))
		} else {
			lines = append(lines, fmt.Sprintf("New sessions on the %s profile start in it.", c.cfg.Profile()))
		}
	}
	if board != "" {
		bound, _ := v.board(board)
		if err != nil {
			lines = append(lines, fmt.Sprintf("Could not bind board %s. %s", bound.Slug, beyond(err)))
		} else {
			lines = append(lines, fmt.Sprintf("New tasks on the board %s are linked to it.", bound.Slug))
		}
	}
	answer := Answer{}
	if c.from.Session != "" {
		var entered []string
		entered, answer.Folder = v.entering(c, made)
		lines = append(lines, entered...)
	}
	answer.Text = strings.Join(lines, "\n")
	return answer, nil
}

// Switches the caller's session to the project's main folder
func (v *Verbs) move(c *call) (Answer, error) {
	text, err := c.named("Provide a project name, slug, or ID.")
	if err != nil {
		return Answer{}, err
	}
	if c.from.Session == "" {
		return Answer{}, errors.New("/projects switch must be run from an active session.")
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	entered, err := v.enter(c.ctx, c.cfg, c.from.Session, project)
	if err != nil {
		return Answer{}, err
	}
	lines, folder := moved(entered, nil)
	return Answer{Text: strings.Join(lines, "\n"), Folder: folder}, nil
}

// Sets or clears the profile's default project for new sessions
func (v *Verbs) use(c *call) (Answer, error) {
	text, err := c.named("Provide a project name, slug, or ID, or 'none' for your home folder.")
	if err != nil {
		return Answer{}, err
	}
	profile := c.cfg.Profile()
	if strings.EqualFold(text, "none") || text == "-" {
		if err := v.projects.Use(c.cfg, ""); err != nil {
			return Answer{}, err
		}
		return Answer{Text: fmt.Sprintf("New sessions on the %s profile start in your home folder again.", profile)}, nil
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	if project.Archived {
		return Answer{}, shelved(project, "new sessions cannot start in it")
	}
	if err := v.projects.Use(c.cfg, project.ID); err != nil {
		return Answer{}, err
	}
	said := fmt.Sprintf("New sessions on the %s profile start in **%s**, in %s.", profile, project.Title(), fsx.Tilde(project.Main()))
	if !fsx.IsDir(project.Main()) {
		said = fmt.Sprintf("New sessions on the %s profile will use **%s** once %s returns, and your home folder until "+
			"then.", profile, project.Title(), fsx.Tilde(project.Main()))
	}
	lines := []string{said}
	answer := Answer{}
	if c.from.Session != "" {
		var entered []string
		entered, answer.Folder = v.entering(c, project)
		lines = append(lines, entered...)
	}
	answer.Text = strings.Join(lines, "\n")
	return answer, nil
}

// Renames a project while keeping its slug
func (v *Verbs) rename(c *call) (Answer, error) {
	if len(c.Words) < 2 {
		return Answer{}, c.Wrong("Provide the project and new name, such as /projects rename payments Card payments.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	name := c.Rest(1)
	changed, err := v.projects.Update(c.ctx, project.ID, projects.Change{Name: &name})
	if err != nil {
		return Answer{}, err
	}
	return Answer{Text: fmt.Sprintf("Renamed `%s` to **%s**.", changed.Slug, changed.Title())}, nil
}

// Sets or clears a project's description
func (v *Verbs) describe(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Provide the project and description, such as /projects describe payments Card payments and their web " +
			"pages.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	text := c.Rest(1)
	changed, err := v.projects.Update(c.ctx, project.ID, projects.Change{Description: &text})
	if err != nil {
		return Answer{}, err
	}
	if changed.Description == "" {
		return Answer{Text: fmt.Sprintf("**%s** no longer has a description.", changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("**%s**: %s", changed.Title(), changed.Description)}, nil
}

// Sets or clears a project's icon
func (v *Verbs) icon(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Provide the project and icon, such as /projects icon payments 💳.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	mark := strings.Join(c.Words[1:], " ")
	changed, err := v.projects.Update(c.ctx, project.ID, projects.Change{Icon: &mark})
	if err != nil {
		return Answer{}, err
	}
	if changed.Icon == "" {
		return Answer{Text: fmt.Sprintf("Cleared icon for **%s**.", changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("Updated icon for **%s**.", changed.Title())}, nil
}

// Sets or clears a project's accent color
func (v *Verbs) color(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Provide the project and color, such as /projects color payments #4f8cff.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	color := strings.Join(c.Words[1:], " ")
	changed, err := v.projects.Update(c.ctx, project.ID, projects.Change{Color: &color})
	if err != nil {
		return Answer{}, err
	}
	if changed.Color == "" {
		return Answer{Text: fmt.Sprintf("Cleared color for **%s**.", changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("Set the color for **%s** to %s.", changed.Title(), changed.Color)}, nil
}

// Adds a folder to a project
func (v *Verbs) add(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Provide the project and folder to add, such as /projects add payments ~/Work/payments-web.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	path, err := v.path(c, c.Words[1], true)
	if err != nil {
		return Answer{}, err
	}
	main := c.Has("main")
	changed, err := v.projects.AddFolder(c.ctx, project.ID, path, c.Value("label"), main)
	if err != nil {
		return Answer{}, err
	}
	added := changed.Folders[len(changed.Folders)-1]
	if main {
		added = changed.Folders[0]
	}
	text := fmt.Sprintf("Added %s to **%s**.", fsx.Tilde(added.Path), changed.Title())
	if main {
		text += " Set as the main folder."
	}
	return Answer{Text: text}, nil
}

// Removes a folder from a project without deleting it from disk
func (v *Verbs) remove(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Provide the project and folder to remove, such as /projects remove payments ~/Work/payments-web.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	path, err := v.path(c, c.Words[1], false)
	if err != nil {
		return Answer{}, err
	}
	changed, err := v.projects.RemoveFolder(c.ctx, project.ID, path)
	if err != nil {
		return Answer{}, err
	}
	removed := path
	for _, folder := range project.Folders {
		if !slices.ContainsFunc(changed.Folders, func(kept projects.Folder) bool { return kept.Path == folder.Path }) {
			removed = folder.Path
			break
		}
	}
	text := fmt.Sprintf("Removed %s from **%s**. The folder itself was not deleted.", fsx.Tilde(removed), changed.Title())
	if changed.Main() != project.Main() {
		text += fmt.Sprintf(" Main folder is now %s.", fsx.Tilde(changed.Main()))
	}
	return Answer{Text: text}, nil
}

// Sets a project's main folder
func (v *Verbs) main(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Provide the project and new main folder, such as /projects main payments " +
			"~/Work/payments-api.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	path, err := v.path(c, c.Words[1], false)
	if err != nil {
		return Answer{}, err
	}
	changed, err := v.projects.SetMain(c.ctx, project.ID, path)
	if err != nil {
		return Answer{}, err
	}
	return Answer{Text: fmt.Sprintf("Main folder for **%s** is now %s.", changed.Title(), fsx.Tilde(changed.Main()))}, nil
}

// Sets or clears a folder's label within a project
func (v *Verbs) label(c *call) (Answer, error) {
	if len(c.Words) < 2 {
		return Answer{}, c.Wrong("Provide the project, folder, and label, such as /projects label payments " +
			"~/Work/payments-web web.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	path, err := v.path(c, c.Words[1], false)
	if err != nil {
		return Answer{}, err
	}
	// Collapse label whitespace into a single line
	label := strs.Line(strings.Join(c.Words[2:], " "))
	changed, err := v.projects.Label(c.ctx, project.ID, path, label)
	if err != nil {
		return Answer{}, err
	}
	labelled := path
	if at := slices.IndexFunc(changed.Folders, func(folder projects.Folder) bool {
		return folder.Path == path || folder.Path == fsx.Resolved(path)
	}); at >= 0 {
		labelled = changed.Folders[at].Path
	}
	if label == "" {
		return Answer{Text: fmt.Sprintf("Cleared label for %s in **%s**.", fsx.Tilde(labelled), changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("Labeled %s in **%s** as %s.", fsx.Tilde(labelled), changed.Title(), label)}, nil
}

// Binds a task board to a project
func (v *Verbs) bind(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Provide the project and task board, such as /projects bind payments ops.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	if project.Archived {
		return Answer{}, shelved(project, "boards cannot be bound to it")
	}
	before, _ := v.board(c.Words[1])
	if err := v.projects.Bind(c.ctx, c.Words[1], project.ID); err != nil {
		return Answer{}, err
	}
	text := fmt.Sprintf("New tasks on the board %s are now linked to **%s**.", before.Slug, project.Title())
	if before.Project != "" && before.Project != project.ID {
		text += fmt.Sprintf(" Moved from **%s**.", v.title(before.Project))
	}
	return Answer{Text: text}, nil
}

// Unbinds a task board from any project
func (v *Verbs) unbind(c *call) (Answer, error) {
	slug, err := c.One("Provide the task board to unlink, such as /projects unbind ops.")
	if err != nil {
		return Answer{}, err
	}
	before, _ := v.board(slug)
	if err := v.projects.Bind(c.ctx, slug, ""); err != nil {
		return Answer{}, err
	}
	return Answer{Text: fmt.Sprintf("New tasks on the board %s are no longer linked to a project.", before.Slug)}, nil
}

// Archives a project and unbinds its boards and active profile associations
func (v *Verbs) archive(c *call) (Answer, error) {
	text, err := c.named("Provide a project name, slug, or ID to archive.")
	if err != nil {
		return Answer{}, err
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	done, err := v.projects.Archive(c.ctx, project.ID, true)
	if done.Project.ID == "" {
		return Answer{}, err
	}
	said := append([]string{fmt.Sprintf("Archived **%s**.", done.Project.Title())}, archival(done, err)...)
	return Answer{Text: strings.Join(said, " ")}, nil
}

// Restores an archived project
func (v *Verbs) restore(c *call) (Answer, error) {
	text, err := c.named("Provide a project name, slug, or ID to restore.")
	if err != nil {
		return Answer{}, err
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	done, err := v.projects.Archive(c.ctx, project.ID, false)
	if err != nil {
		return Answer{}, err
	}
	return Answer{Text: fmt.Sprintf("Restored **%s**.", done.Project.Title())}, nil
}

// Permanently deletes an archived project while keeping its folders and tasks
func (v *Verbs) drop(c *call) (Answer, error) {
	text, err := c.named("Provide an archived project name, slug, or ID to delete.")
	if err != nil {
		return Answer{}, err
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	said := fmt.Sprintf("Deleted **%s**. Its folders and linked tasks remain.", project.Title())
	if err := v.projects.Delete(c.ctx, project.ID); err != nil {
		if !v.deleted(project.ID) {
			return Answer{}, err
		}
		said += " " + strs.Full(reason(err))
	}
	return Answer{Text: said}, nil
}
