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

// The words of /projects as chats and the screen run them: each verb on the projects of this computer, as the profile and the session they
// come from
type Verbs struct {
	config   *config.Config
	projects *projects.Projects
	sessions *sessions.Registry
}

// Who runs words of /projects: the profile they act as and the session they were typed in, empty for none
type From struct {
	Profile, Session string
	// Folder relative folders of the words are read from, the session's own when empty
	Cwd string
	// A person a chat app limits to some of its commands, who runs only the verbs that read
	Limited bool
	// Typed in a chat through /projects rather than on the Projects screen: they bring into a project only folders inside the folder the
	// chat's session works in
	Chat bool
}

// What words of /projects answered: the text a person reads, and the folder the session moved to, empty when it stayed
type Answer struct {
	Text, Folder string
}

// The verbs of /projects, each with what it does, and how to learn what one takes
const guide = "**/projects** — named groups of folders sessions work in.\n" +
	"\n" +
	"  `list` [--all]             The projects, the one this session works in and the one new sessions start in\n" +
	"  `show <project>`           One project whole\n" +
	"  `create <name> [folder]…`  Make a project, of this session's folder when you name none, and move this session into it\n" +
	"  `switch <project>`         Move this session into the project's main folder\n" +
	"  `use <project>|none`       Start new sessions in the project, and move this session into it\n" +
	"  `rename <project> <name>`  Give it another name\n" +
	"  `describe <project> [text]`  Say what it is for, nothing to clear it\n" +
	"  `icon <project> [mark]`    Set the mark shown before its name, nothing to clear it\n" +
	"  `add <project> <folder>`   One more folder; --label L, --main\n" +
	"  `remove <project> <folder>`  Take a folder out of it; the folder itself stays\n" +
	"  `main <project> <folder>`  Make one of its folders the main one\n" +
	"  `label <project> <folder> [label]`  Say what a folder is to it, nothing to clear it\n" +
	"  `bind <project> <board>`   Link the new tasks of a board of the task board to it\n" +
	"  `unbind <board>`           Link the new tasks of the board to no project\n" +
	"  `archive <project>`        Hide it and stop matching its folders\n" +
	"  `restore <project>`        Bring it back from the archive\n" +
	"  `delete <project>`         Delete an archived project for good\n" +
	"\n" +
	"A project is named by its name, slug or id. `/projects help <command>` shows what a command takes."

// What /projects help answers
func (v *Verbs) Help() string {
	return guide
}

// A verb of /projects: its name and the names it also answers to, what it takes as /projects help shows it, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that stand alone and of those that take a value, separated by spaces
	flags, values string
	// It only reads the projects, so a person a chat app limits runs it
	reads bool
	run   func(c *call) (Answer, error)
}

// One run of a verb: the context, who runs it and the settings of the profile they act as, the verb, and what it was given in the line as
// typed
type call struct {
	ctx  context.Context
	from From
	cfg  *config.Config
	verb verb
	slash.Given
}

// Runs the words after /projects: an error the person reads for words refused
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

// What /projects help answers of the word: what the verb it names takes, all of /projects for help itself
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

// Error of a word that names no verb of /projects
func unknown(word string) error {
	return fmt.Errorf("There is no /projects %s. /projects help lists what it does.", strs.Typed(word))
}

// Verb the word names, by its name or one it also answers to
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// What /projects help answers of the verb
func (spec verb) synopsis() string {
	return "Usage: /projects " + spec.usage
}

// The words of the verb as one text on one line, such as the name of a project of several words typed without quotes; a usage error saying
// why when there are none
func (c *call) named(why string) (string, error) {
	if text := strs.Line(strings.Join(c.Words, " ")); text != "" {
		return text, nil
	}
	return "", c.Wrong(why)
}

// Session of the id as the store of the profile keeps it, nil for no id: not found when it is not one of the profile's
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
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no session %s of %s. Your sessions are in /sessions.", id,
			cfg.Profile()))
	}
	return session, nil
}

// Folder the session the words came from works in, empty when they came from none: not found when the session is not one of the profile's
func (v *Verbs) folder(ctx context.Context, cfg *config.Config, from From) (string, error) {
	session, err := v.session(ctx, cfg, from.Session)
	return session.GetDirectory(), err
}

// Moves the session of the words to work in another folder, as /cd does: a relative folder read in the one it works in, and from a chat
// only into a folder inside that one or of a project. With no folder named, says the one it works in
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
			return "This session works in no folder. Name one, such as /cd ~/code/site.", nil
		}
		return "This session works in " + fsx.Tilde(folder) + ".", nil
	}
	moved, err := v.projects.Move(ctx, cfg, from.Session, expanded(strings.TrimSpace(text)), from.Chat)
	if err != nil {
		return "", err
	}
	return strings.Join(slices.DeleteFunc(moved.Lines, func(line string) bool { return line == "" }), "\n"), nil
}

// Moves the session of the id into the main folder of the project, unless the project is archived or the session names the folder it works
// in itself: one a code editor shows, whose folder is the one the editor has open, and one that works for another session, in the folder
// that session gave it. Such a session already in a folder of the project is told it stays there, as any other is
func (v *Verbs) enter(ctx context.Context, cfg *config.Config, id string, project projects.Project) (projects.Entered, error) {
	if project.Archived {
		return projects.Entered{}, shelved(project, "no session moves into it")
	}
	session, err := v.session(ctx, cfg, id)
	if err != nil {
		return projects.Entered{}, err
	}
	if in, ok := v.projects.Of(session.GetDirectory()); ok && in.ID == project.ID {
		return v.projects.Enter(ctx, cfg, id, project)
	}
	switch {
	case session.GetSource() == acp.Source:
		return projects.Entered{}, fmt.Errorf("A code editor shows this session and names the folder it works in, so it stays in %s. "+
			"Open %s in the editor to work in the project %s.", fsx.Tilde(session.GetDirectory()), fsx.Tilde(project.Main()),
			project.Title())
	case session.GetDelegatedFrom() != "":
		return projects.Entered{}, fmt.Errorf("This session works for another session, in the folder that session gave it, so it stays "+
			"in %s. Move that session into the project %s instead.", fsx.Tilde(session.GetDirectory()), project.Title())
	}
	return v.projects.Enter(ctx, cfg, id, project)
}

// Folder relative folders of the words are read in: the one they came from, else the one their session works in; empty for none
func (v *Verbs) base(c *call) (string, error) {
	if c.from.Cwd != "" {
		return c.from.Cwd, nil
	}
	return v.folder(c.ctx, c.cfg, c.from)
}

// Folder word made whole: a leading ~ written out, and a relative one read in the base folder; left relative when there is no base folder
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

// Path as typed with a leading ~ written out, as the projects read it: the home folder for ~ alone or before a separator, the home folder
// of the user of the name for ~name; left as it is when there is no such home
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

// Folder of this computer the word names, made whole in the folder relative folders of the words are read in. Words typed in a chat bring
// into a project only a folder inside the folder the chat's session works in, its links followed; a folder a project holds already, named
// to take it out, make it the main one or label it, reaches nothing new, and so does any folder named on the Projects screen
func (v *Verbs) path(c *call, text string, brings bool) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", errors.New("Name the folder by its whole path, such as ~/code/site.")
	}
	base, err := v.base(c)
	if err != nil {
		return "", err
	}
	path := whole(base, text)
	switch {
	case !filepath.IsAbs(path):
		return "", errors.New("Name the folder by its whole path, such as ~/code/site.")
	case !c.from.Chat || !brings:
		return path, nil
	case base == "":
		return "", errors.New("This chat works in no folder, so /projects brings no folder of this computer into a project from it. Name " +
			"the folder on the Projects screen of the terminal app.")
	}
	if real := fsx.Resolved(path); !fsx.Within(real, fsx.Resolved(base)) {
		named := fsx.Tilde(path)
		if real != path {
			named += ", which leads to " + fsx.Tilde(real) + ","
		}
		return "", fmt.Errorf("From a chat, /projects brings into a project only folders inside the folder the chat works in, %s, and %s "+
			"is outside it. Name the folder on the Projects screen of the terminal app.", fsx.Tilde(base), named)
	}
	return path, nil
}

// Whether the word is a bare name rather than a path: no separator, no ~ and no leading dot
func bare(word string) bool {
	return !strings.ContainsAny(word, "/"+string(filepath.Separator)) && !strings.HasPrefix(word, "~") && !strings.HasPrefix(word, ".")
}

// Text of an error as a person reads it, without the code an error of a service carries; an error that wraps one keeps its own words
func reason(err error) string {
	if failure, ok := err.(*connect.Error); ok {
		return failure.Message()
	}
	return err.Error()
}

// Why the later step of a change of the projects failed, as a sentence of its own after one that words that step: the cause the error of
// the change wraps, such as why a board was not bound to a project made
func beyond(err error) string {
	if cause := errors.Unwrap(err); cause != nil {
		err = cause
	}
	return strs.Full(reason(err))
}

// Lines of a move of a session into a project, and the folder it moved to, empty when it stayed: what the move said, the host's words of
// where the session's commands start among them, or why it did not happen
func moved(entered projects.Entered, err error) ([]string, string) {
	switch {
	case err != nil:
		return []string{"This session did not move into it. " + strs.Full(reason(err))}, ""
	case entered.Stayed:
		return slices.Clone(entered.Lines), ""
	}
	return slices.Clone(entered.Lines), entered.Folder
}

// Moves the session the words came from into the project: the lines of what happened, or why it did not, and the folder it moved to, empty
// when it stayed
func (v *Verbs) entering(c *call, project projects.Project) ([]string, string) {
	entered, err := v.enter(c.ctx, c.cfg, c.from.Session, project)
	return moved(entered, err)
}

// Why new sessions of the profile still start where they did, as a sentence after what was done
func unused(profile string, err error) string {
	return fmt.Sprintf("New sessions of %s still start where they did. %s", profile, strs.Full(reason(err)))
}

// Where new sessions start while the main folder of the project they are to start in is gone from this computer; empty while it is there
func gone(project projects.Project) string {
	if fsx.IsDir(project.Main()) {
		return ""
	}
	return fmt.Sprintf("Its main folder %s is gone from this computer, so new sessions start in your home folder until it is back.",
		fsx.Tilde(project.Main()))
}

// Refusal of an archived project for what the words would do with it, naming the words that bring it back
func shelved(project projects.Project, what string) error {
	return fmt.Errorf("The project %s is archived, so %s. /projects restore %s brings it back.", project.Title(), what, project.Slug)
}

// What archiving a project did besides, each a sentence of its own: the boards bound to none now, the profiles whose new sessions start in
// the home folder again, and the host's own words for the boards still bound to it
func archival(done projects.Archived, err error) []string {
	var said []string
	switch len(done.Boards) {
	case 0:
	case 1:
		said = append(said, fmt.Sprintf("The board %s was bound to it and is bound to none now.", done.Boards[0]))
	default:
		said = append(said, fmt.Sprintf("The boards %s were bound to it and are bound to none now.", strs.And(done.Boards)))
	}
	if len(done.Profiles) > 0 {
		said = append(said, fmt.Sprintf("New sessions of %s start in the home folder again.", strs.And(done.Profiles)))
	}
	if err != nil {
		said = append(said, strs.Full(reason(err)))
	}
	return said
}

// Board of tasks the text names in any case as the feature that keeps it lists it, with the project it is bound to; the text itself, bound
// to none, and false when no feature lists it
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

// Title of the project of the id as a person reads it, the id itself when the project is gone
func (v *Verbs) title(id string) string {
	project, err := v.projects.Get(id)
	if err != nil {
		return id
	}
	return project.Title()
}

// Whether the project of the id is gone from the projects
func (v *Verbs) deleted(id string) bool {
	_, err := v.projects.Get(id)
	_, ok := errors.AsType[*projects.Unknown](err)
	return ok
}

// Folder of a project as a person reads it: where it is, what it is to the project, and whether it is gone from this computer
func held(folder projects.Folder) string {
	text := fsx.Tilde(folder.Path)
	if folder.Label != "" {
		text += " (" + folder.Label + ")"
	}
	if !fsx.IsDir(folder.Path) {
		text += " — gone from this computer"
	}
	return text
}

// Verbs of /projects, each with what it takes and does, in the order /projects help names them
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list [--all]", flags: "all", reads: true, run: v.list},
		{name: "show", usage: "show <project>", reads: true, run: v.show},
		{name: "create", usage: "create <name> [folder]… [--slug S] [--about T] [--icon I] [--board B] [--use]", flags: "use",
			values: "slug about icon board", run: v.create},
		{name: "switch", usage: "switch <project>", run: v.move},
		{name: "use", usage: "use <project>|none", run: v.use},
		{name: "rename", usage: "rename <project> <name>…", run: v.rename},
		{name: "describe", usage: "describe <project> [text]…", run: v.describe},
		{name: "icon", usage: "icon <project> [mark]", run: v.icon},
		{name: "add", usage: "add <project> <folder> [--label L] [--main]", flags: "main", values: "label", run: v.add},
		{name: "remove", aliases: []string{"rm"}, usage: "remove <project> <folder>", run: v.remove},
		{name: "main", usage: "main <project> <folder>", run: v.main},
		{name: "label", usage: "label <project> <folder> [label]…", run: v.label},
		{name: "bind", usage: "bind <project> <board>", run: v.bind},
		{name: "unbind", usage: "unbind <board>", run: v.unbind},
		{name: "archive", usage: "archive <project>", run: v.archive},
		{name: "restore", usage: "restore <project>", run: v.restore},
		{name: "delete", usage: "delete <project>", run: v.drop},
	}
}

// The projects, one line each, the archived ones too when asked, marked with the one new sessions of the profile start in and the one the
// session works in
func (v *Verbs) list(c *call) (Answer, error) {
	if len(c.Words) > 0 {
		return Answer{}, c.Wrong(fmt.Sprintf("/projects list takes no words but --all, and %s is none of them.", strs.Typed(c.Words[0])))
	}
	kept, err := v.projects.List(c.Has("all"))
	if err != nil {
		return Answer{}, err
	}
	if len(kept) == 0 {
		if every, err := v.projects.List(true); err == nil && len(every) > 0 {
			return Answer{Text: "Every project is archived. /projects list --all shows them, and /projects create <name> [folder] makes " +
				"one of a folder, this session's own when you name none."}, nil
		}
		return Answer{Text: "No projects yet. /projects create <name> [folder] makes one of a folder, this session's own when you name " +
			"none."}, nil
	}
	folder, err := v.folder(c.ctx, c.cfg, c.from)
	if err != nil {
		return Answer{}, err
	}
	here, in := v.projects.Of(folder)
	active, working := v.projects.Active(c.cfg)
	lines := make([]string, 0, len(kept)+2)
	for _, project := range kept {
		line := fmt.Sprintf("- **%s** (`%s`) — %s", project.Title(), project.Slug, fsx.Tilde(project.Main()))
		missing := !fsx.IsDir(project.Main())
		if missing {
			line += " (gone from this computer)"
		}
		if more := len(project.Folders) - 1; more > 0 {
			line += " and " + strs.Count(more, "more folder")
		}
		if project.Archived {
			line += " · archived"
		}
		switch {
		case working && project.ID == active.ID && missing:
			line += " · new sessions start here once its main folder is back, in your home folder until then"
		case working && project.ID == active.ID:
			line += " · new sessions start here"
		}
		if in && project.ID == here.ID {
			line += " · this session works here"
		}
		lines = append(lines, line)
	}
	if !working {
		lines = append(lines, "", "New sessions start in your home folder. /projects use <project> starts them in a project.")
	}
	return Answer{Text: strings.Join(lines, "\n")}, nil
}

// One project whole: what it is for, its folders, the boards bound to it, and whether the profile and the session work in it
func (v *Verbs) show(c *call) (Answer, error) {
	text, err := c.named("Name the project to show, by its name, slug or id.")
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
		lines = append(lines, "It is for: "+project.Description)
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
		lines = append(lines, "Some boards of tasks could not be read, so this may not name every board bound to it. "+
			strs.Full(reason(err)))
	}
	if active, ok := v.projects.Active(c.cfg); ok && active.ID == project.ID {
		if fsx.IsDir(project.Main()) {
			lines = append(lines, fmt.Sprintf("New sessions of %s start here.", c.cfg.Profile()))
		} else {
			lines = append(lines, fmt.Sprintf("New sessions of %s start here once its main folder is back, in your home folder until then.",
				c.cfg.Profile()))
		}
	}
	if in, ok := v.projects.Of(folder); ok && in.ID == project.ID {
		lines = append(lines, fmt.Sprintf("This session works here, in %s.", fsx.Tilde(folder)))
	}
	lines = append(lines, "Made "+project.Created.Local().Format("2006-01-02")+".")
	return Answer{Text: strings.Join(lines, "\n")}, nil
}

// Makes a project of the folders named, else of the folder the words came from, binds the board named to it, has the profile work in it
// when asked, and moves the session the words came from into it
func (v *Verbs) create(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Name the project, such as /projects create Payments ~/Work/payments.")
	}
	var folders []string
	for _, word := range c.Words[1:] {
		path, err := v.path(c, word, true)
		if err != nil {
			return Answer{}, err
		}
		if bare(word) && !fsx.IsDir(path) {
			return Answer{}, c.Wrong(fmt.Sprintf("There is no folder %s on this computer. A name of several words goes in quotes, such as "+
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
			return Answer{}, errors.New("Name a folder of the project, such as /projects create Payments ~/Work/payments.")
		}
		folders = append(folders, base)
	}
	board := c.Value("board")
	made, err := v.projects.Create(c.ctx, projects.Spec{Name: c.Words[0], Slug: c.Value("slug"), Description: c.Value("about"),
		Icon: c.Value("icon"), Folders: folders, Board: board})
	if made.ID == "" {
		return Answer{}, err
	}
	first := fmt.Sprintf("Made the project **%s** (`%s`) of %s", made.Title(), made.Slug, fsx.Tilde(made.Main()))
	if more := len(made.Folders) - 1; more > 0 {
		first += " and " + strs.Count(more, "more folder")
	}
	lines := []string{first + "."}
	if c.Has("use") {
		if err := v.projects.Use(c.cfg, made.ID); err != nil {
			lines = append(lines, unused(c.cfg.Profile(), err))
		} else {
			lines = append(lines, fmt.Sprintf("New sessions of %s start in it.", c.cfg.Profile()))
		}
	}
	if board != "" {
		bound, _ := v.board(board)
		if err != nil {
			lines = append(lines, fmt.Sprintf("The board %s was not bound to it. %s", bound.Slug, beyond(err)))
		} else {
			lines = append(lines, fmt.Sprintf("New tasks of the board %s are linked to it.", bound.Slug))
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

// Moves the session the words came from into the main folder of the project
func (v *Verbs) move(c *call) (Answer, error) {
	text, err := c.named("Name the project to move this session into, by its name, slug or id.")
	if err != nil {
		return Answer{}, err
	}
	if c.from.Session == "" {
		return Answer{}, errors.New("/projects switch moves the session it is typed in, and this is none.")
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

// Has new sessions of the profile start in the main folder of the project, or in the home folder for none, and moves the session the words
// came from into it
func (v *Verbs) use(c *call) (Answer, error) {
	text, err := c.named("Name the project new sessions start in, by its name, slug or id, or none for your home folder.")
	if err != nil {
		return Answer{}, err
	}
	profile := c.cfg.Profile()
	if strings.EqualFold(text, "none") || text == "-" {
		if err := v.projects.Use(c.cfg, ""); err != nil {
			return Answer{}, err
		}
		return Answer{Text: fmt.Sprintf("New sessions of %s start in your home folder again.", profile)}, nil
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	if project.Archived {
		return Answer{}, shelved(project, "new sessions can't start in it")
	}
	if err := v.projects.Use(c.cfg, project.ID); err != nil {
		return Answer{}, err
	}
	said := fmt.Sprintf("New sessions of %s start in **%s**, in %s.", profile, project.Title(), fsx.Tilde(project.Main()))
	if !fsx.IsDir(project.Main()) {
		said = fmt.Sprintf("New sessions of %s start in **%s** once its main folder %s is back, in your home folder until then.", profile,
			project.Title(), fsx.Tilde(project.Main()))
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

// Gives the project another name, its slug kept
func (v *Verbs) rename(c *call) (Answer, error) {
	if len(c.Words) < 2 {
		return Answer{}, c.Wrong("Name the project, then the name it takes, such as /projects rename payments Card payments.")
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

// Says what the project is for, or clears it for no words
func (v *Verbs) describe(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Name the project, then what it is for, such as /projects describe payments Card payments and their web " +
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
		return Answer{Text: fmt.Sprintf("**%s** says nothing of what it is for now.", changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("**%s** is for: %s", changed.Title(), changed.Description)}, nil
}

// Sets the mark shown before the project's name, or clears it for none
func (v *Verbs) icon(c *call) (Answer, error) {
	if len(c.Words) == 0 {
		return Answer{}, c.Wrong("Name the project, then the mark shown before its name, such as /projects icon payments 💳.")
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
		return Answer{Text: fmt.Sprintf("**%s** has no mark now.", changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("**%s** has its mark now.", changed.Title())}, nil
}

// Adds a folder to the project, as its main folder when asked
func (v *Verbs) add(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Name the project, then the folder it takes, such as /projects add payments ~/Work/payments-web.")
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
		text += " It is the main folder now."
	}
	return Answer{Text: text}, nil
}

// Takes a folder out of the project, the folder itself left as it is
func (v *Verbs) remove(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Name the project, then the folder it lets go of, such as /projects remove payments ~/Work/payments-web.")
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
	text := fmt.Sprintf("Took %s out of **%s**; the folder itself stays.", fsx.Tilde(removed), changed.Title())
	if changed.Main() != project.Main() {
		text += fmt.Sprintf(" Its main folder is %s now.", fsx.Tilde(changed.Main()))
	}
	return Answer{Text: text}, nil
}

// Makes one of the project's folders its main one
func (v *Verbs) main(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Name the project, then the folder that becomes its main one, such as /projects main payments " +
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
	return Answer{Text: fmt.Sprintf("The main folder of **%s** is %s now.", changed.Title(), fsx.Tilde(changed.Main()))}, nil
}

// Says what one of the project's folders is to it, such as web, or clears it for no words
func (v *Verbs) label(c *call) (Answer, error) {
	if len(c.Words) < 2 {
		return Answer{}, c.Wrong("Name the project, then its folder and what the folder is to it, such as /projects label payments " +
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
	// The label as the project keeps it: its words on one line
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
		return Answer{Text: fmt.Sprintf("%s of **%s** has no label now.", fsx.Tilde(labelled), changed.Title())}, nil
	}
	return Answer{Text: fmt.Sprintf("%s of **%s** is labelled %s now.", fsx.Tilde(labelled), changed.Title(), label)}, nil
}

// Binds a board of tasks to the project, so the board's new tasks are linked to it
func (v *Verbs) bind(c *call) (Answer, error) {
	if len(c.Words) != 2 {
		return Answer{}, c.Wrong("Name the project, then the board of the task board whose new tasks are linked to it, such as " +
			"/projects bind payments ops.")
	}
	project, err := v.projects.Get(c.Words[0])
	if err != nil {
		return Answer{}, err
	}
	if project.Archived {
		return Answer{}, shelved(project, "no board can be bound to it")
	}
	before, _ := v.board(c.Words[1])
	if err := v.projects.Bind(c.ctx, c.Words[1], project.ID); err != nil {
		return Answer{}, err
	}
	text := fmt.Sprintf("New tasks of the board %s are linked to **%s** now.", before.Slug, project.Title())
	if before.Project != "" && before.Project != project.ID {
		text += fmt.Sprintf(" Before, they were linked to **%s**.", v.title(before.Project))
	}
	return Answer{Text: text}, nil
}

// Binds a board of tasks to no project, so the board's new tasks are linked to none
func (v *Verbs) unbind(c *call) (Answer, error) {
	slug, err := c.One("Name the board of the task board whose new tasks are linked to no project from now on, such as /projects " +
		"unbind ops.")
	if err != nil {
		return Answer{}, err
	}
	before, _ := v.board(slug)
	if err := v.projects.Bind(c.ctx, slug, ""); err != nil {
		return Answer{}, err
	}
	return Answer{Text: fmt.Sprintf("New tasks of the board %s are linked to no project now.", before.Slug)}, nil
}

// Archives the project: hidden from the lists, holding no session, its boards bound to none and no profile working in it
func (v *Verbs) archive(c *call) (Answer, error) {
	text, err := c.named("Name the project to archive, by its name, slug or id.")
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

// Brings an archived project back
func (v *Verbs) restore(c *call) (Answer, error) {
	text, err := c.named("Name the project to restore, by its name, slug or id.")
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

// Deletes an archived project for good, its folders and the tasks linked to it left as they are
func (v *Verbs) drop(c *call) (Answer, error) {
	text, err := c.named("Name the archived project to delete, by its name, slug or id.")
	if err != nil {
		return Answer{}, err
	}
	project, err := v.projects.Get(text)
	if err != nil {
		return Answer{}, err
	}
	said := fmt.Sprintf("Deleted **%s** for good. Its folders and the tasks linked to it stay.", project.Title())
	if err := v.projects.Delete(c.ctx, project.ID); err != nil {
		if !v.deleted(project.ID) {
			return Answer{}, err
		}
		said += " " + strs.Full(reason(err))
	}
	return Answer{Text: said}, nil
}
