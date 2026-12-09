package app

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	projectsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Describes how the screen handles a change once the service made it
type outcome struct {
	// Project as shown in its row before the change, used to report what was done when the answer does not list it
	was *projectsv1.Project
	// The terminal moves into the project's main folder when no focused window has a session, because the profile works in the project
	// after the change
	window bool
	// The change moves the focused session, so it is not sent again without a session once that session is gone
	entering bool
	// Builds the report of what was done to the project, using the project from the answer and adding the service message. It also reports
	// whether the answer shows part of the change left undone, which then shows as a failure
	said func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool)
}

// Makes a change through the call, passing it the focused window's session, shows that it is saving meanwhile, then shows what the service
// answered. One change goes at a time, so a key pressed again while one is in flight does nothing. The form the change came from cannot be
// sent twice and stays open with its typed values when the service refused the change. A refusal shows along the bottom and the projects
// are read again, because a change refused partway may have changed them. A change refused because the focused session is gone, for
// example deleted from another terminal, is sent again without a session, unless the change moves that session
func (p *page) change(form *cards.Form, call func(session string) (*projectsv1.ChangeResponse, error), after outcome) tea.Cmd {
	if p.saving {
		return nil
	}
	p.saving = true
	if form != nil {
		form.SetBusy(true)
	}
	p.hub.Busy("Saving...")
	session := p.session
	return tui.Async(func() func() tea.Cmd {
		changed, err := call(session)
		lost := p.lost(session, err)
		if lost && !after.entering {
			changed, err = call("")
		}
		// Whether the changed project's main folder exists on this computer, checked here off the UI loop for a change that moves the
		// terminal there
		there := err == nil && after.window && fsx.IsDir(mainOf(after.now(changed)))
		return func() tea.Cmd {
			p.saving = false
			if form != nil {
				form.SetBusy(false)
			}
			if lost {
				p.forget(session)
			}
			switch {
			case lost && after.entering:
				return tea.Batch(p.hub.Fail("This session is gone, perhaps deleted from another terminal, so nothing moved into "+
					after.was.GetTitle()+"."), p.load(nil))
			case err != nil:
				return tea.Batch(p.hub.Fail(strs.Full(lang.Reason(err))), p.load(nil))
			}
			return p.applied(form, changed, after, there)
		}
	})
}

// Returns the changed project's ID: the one in the service answer, otherwise the ID from the row the change came from
func (o outcome) id(changed *projectsv1.ChangeResponse) string {
	return cmp.Or(changed.GetProject(), o.was.GetId())
}

// Returns the changed project from the service answer, otherwise the project shown in its row before the change
func (o outcome) now(changed *projectsv1.ChangeResponse) *projectsv1.Project {
	if now := find(changed.GetList(), o.id(changed)); now != nil {
		return now
	}
	return o.was
}

// Finishes a change the service made: it shows the answered rows with the cursor on the changed project, closes the form the change came
// from, moves the terminal into the main folder when asked and no session is focused, and reports what was done along with the service
// message, as a failure when part of the change was left undone or the terminal could not move. A focused session that moved takes the
// terminal with it, like every session move, once its state says where it works, so the terminal is not moved here a second time. The there
// argument says whether the main folder exists on this computer, as checked off the UI loop
func (p *page) applied(form *cards.Form, changed *projectsv1.ChangeResponse, after outcome, there bool) tea.Cmd {
	listed := changed.GetList()
	var cmds []tea.Cmd
	if listed != nil {
		p.take(listed, after.id(changed))
	} else {
		cmds = append(cmds, p.load(nil))
	}
	if form != nil {
		cmds = append(cmds, p.hub.Close(form))
	}
	now := after.now(changed)
	said, undone := after.said(now, changed)
	if after.window && p.front == "" && !gone(now) && !holds(now, p.kit.Env.WorkDir()) {
		if moved := moveWindow(p.kit, mainOf(now), there); moved != "" {
			said, undone = said+" "+moved, true
		}
	}
	if undone {
		return tea.Batch(append(cmds, p.hub.Fail(said))...)
	}
	return tea.Batch(append(cmds, p.hub.Done(said))...)
}

// Builds the report of a change: the screen's sentence, followed by the service message as a separate sentence
func told(said, more string) string {
	if more = strs.Line(more); more != "" {
		return said + " " + strs.Full(more)
	}
	return said
}

// Whether the answered task boards show that the board did not end up bound to the project with the given id. It returns false when the
// answer does not list the board, since nothing is known about it
func unbound(listed *projectsv1.ListResponse, board, id string) bool {
	boards := listed.GetBoards()
	at := slices.IndexFunc(boards, func(each *projectsv1.Board) bool { return strings.EqualFold(each.GetSlug(), board) })
	return at >= 0 && boards[at].GetProject() != id
}

// Whether the answered task boards show a board still bound to the project with the given id
func bound(listed *projectsv1.ListResponse, id string) bool {
	return slices.ContainsFunc(listed.GetBoards(), func(board *projectsv1.Board) bool { return board.GetProject() == id })
}

// Moves the terminal into the folder, the same way the worktrees screen moves it into a worktree and a window moves it with its session. A
// folder that is not on this computer, as with a server on another machine, is not entered and nothing is reported, and a window reports
// nothing in that case either. A terminal that could not enter a folder on this computer stays where it was. The there argument says
// whether the folder is on this computer, checked off the UI loop beforehand. It returns the reason as sentences to add to the report, or
// an empty string when the terminal moved or stays because the folder is elsewhere
func moveWindow(kit *tui.Kit, folder string, there bool) string {
	if !there {
		return ""
	}
	if err := kit.Move(folder); err != nil {
		return "This terminal could not move into " + folder + ". " + strs.Full(err.Error())
	}
	return ""
}

// Opens the long choice list for a form field in a picker, showing what each choice means beside it, and keeps the picked choice in the
// field
func (p *page) choose(f *cards.Form, field cards.Field) tea.Cmd {
	choices := make([]tui.Choice, len(field.Choices))
	for i, choice := range field.Choices {
		choices[i] = tui.Choice{ID: choice.Value, Title: choice.Label, Detail: choice.Meaning}
	}
	return p.kit.Pick(p.hub, field.Label, "Choose", choices, f.Values()[field.ID], func(choice tui.Choice) tea.Cmd {
		return f.Commit(field.ID, choice.ID)
	})
}

// Asks one thing over the list in a form of the one field, its help under it, enter sending what was typed, trimmed
func (p *page) question(title string, field cards.Field, submit string, send func(f *cards.Form, text string) tea.Cmd) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: []cards.Field{field},
		Submit: submit,
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			return send(f, strings.TrimSpace(values[field.ID]))
		},
	})
	return p.hub.Push(form)
}

// Returns the focused session's working folder, otherwise the terminal folder. Relative folder paths are resolved against it
func (p *page) base() string {
	return cmp.Or(p.view.GetFolder(), p.kit.Env.WorkDir())
}

// Says who works in the base folder for relative paths, in words for a message: this session, otherwise this terminal
func (p *page) whose() string {
	if p.view.GetFolder() != "" {
		return "this session"
	}
	return "this terminal"
}

// Returns the folder a form offers to add, written with ~ for the home folder: the focused session's folder, otherwise the terminal folder.
// The offer stays empty when the base folder is unfit for a project: the home folder, a folder that contains it, or the top of a disk. The
// offer is made again only once its base folder changed, because the list asks for it again while it has no rows
func (p *page) offered() string {
	base := p.base()
	if o := &p.offer; o.ok && o.base == base {
		return o.said
	}
	folder, said := filepath.Clean(base), ""
	if (p.home == "" || !fsx.Within(p.home, folder)) && filepath.Dir(folder) != folder {
		said = fsx.Tilde(folder)
	}
	p.offer.ok, p.offer.base, p.offer.said = true, base, said
	return said
}

// Builds the full path for a typed folder: trimmed, with a leading ~ expanded to the home folder, a relative path joined to the base folder
// its field completed it from, and cleaned. It returns an empty string for empty text. A path starting with ~name, another user's home
// folder, stays as typed for the service to expand
func whole(base, text string) string {
	if text = strings.TrimSpace(text); text == "" {
		return ""
	}
	if text = fsx.ExpandHome(text); !filepath.IsAbs(text) && !strings.HasPrefix(text, "~") {
		text = filepath.Join(base, text)
	}
	return filepath.Clean(text)
}

// Splits typed folders on the PATH list separator into full paths, joining each relative path to the base folder and leaving out empty
// entries
func split(base, text string) []string {
	var paths []string
	for _, part := range strings.Split(text, string(os.PathListSeparator)) {
		if path := whole(base, part); path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

// Builds picker choices for the project's folders, main folder first, each shown with ~ for the home folder and its role in the project
func folderChoices(project *projectsv1.Project) []tui.Choice {
	folders := project.GetFolders()
	choices := make([]tui.Choice, len(folders))
	for i, folder := range folders {
		var about []string
		if i == 0 {
			about = append(about, "main folder")
		}
		if label := folder.GetLabel(); label != "" {
			about = append(about, label)
		}
		if folder.GetMissing() {
			about = append(about, "gone from this computer")
		}
		choices[i] = tui.Choice{ID: folder.GetPath(), Title: fsx.Tilde(folder.GetPath()), Detail: strings.Join(about, " · ")}
	}
	return choices
}

// Returns the folder a change added to the project as stored by the service, with links resolved, or the typed folder when the answer
// does not show it
func added(was, now *projectsv1.Project, typed string) string {
	for _, folder := range now.GetFolders() {
		if !slices.ContainsFunc(was.GetFolders(), func(old *projectsv1.Folder) bool { return old.GetPath() == folder.GetPath() }) {
			return folder.GetPath()
		}
	}
	return typed
}

// Returns the label the service stored for the project folder at the path, or the given label when the answer does not show the folder
func labelled(project *projectsv1.Project, path, given string) string {
	folders := project.GetFolders()
	if at := slices.IndexFunc(folders, func(folder *projectsv1.Folder) bool { return folder.GetPath() == path }); at >= 0 {
		return folders[at].GetLabel()
	}
	return given
}

// Opens the form for a new project: its name, its folders with the session folder filled in, its purpose, and under more options the task
// board bound to it, its mark and its slug. Then whether the profile works in it at once, moving the focused session and the terminal into
// it. The form cannot be sent twice while the service has not answered, and stays open with its typed values when the service refused
func (p *page) create() tea.Cmd {
	base := p.base()
	fields := []cards.Field{
		{ID: "name", Label: "Name", Required: true},
		{ID: "folders", Label: "Folders", Value: p.offered(), Path: cards.PathFolder, Base: base, Required: true,
			Help: "Folders separated by " + string(os.PathListSeparator) + ". The first is the main folder."},
		{ID: "about", Label: "Purpose"},
	}
	if boards := p.view.GetBoards(); len(boards) > 0 {
		var choices []cards.Choice
		for _, board := range boards {
			choice := cards.Choice{Value: board.GetSlug(), Label: cmp.Or(board.GetName(), board.GetSlug())}
			if other := board.GetProject(); other != "" {
				choice.Meaning = "Bound to " + p.titled(other) + " now"
			}
			choices = append(choices, choice)
		}
		fields = append(fields, cards.Field{ID: "board", Label: "Board", Kind: cards.FieldChoice, Choices: choices, Unset: true, More: true,
			Help: "A task board to link new tasks from"})
	}
	fields = append(fields,
		cards.Field{ID: "icon", Label: "Mark", More: true, Help: "A short mark shown before its name"},
		cards.Field{ID: "slug", Label: "Slug", More: true, Help: "Short name commands and branches use"},
		cards.Field{ID: "use", Label: "Use project", Kind: cards.FieldBool, Value: "true", Help: p.moves(nil)})
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New project",
		Intro:  []string{"Groups folders into a named project."},
		Fields: fields,
		Submit: "Create",
		Pick:   p.choose,
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			name, board, use := strs.Line(values["name"]), values["board"], values["use"] == "true"
			slug, about, icon := strings.TrimSpace(values["slug"]), strings.TrimSpace(values["about"]), strings.TrimSpace(values["icon"])
			paths := split(base, values["folders"])
			return p.change(f, func(session string) (*projectsv1.ChangeResponse, error) {
				return p.service.Create(p.kit.Env.Ctx, &projectsv1.CreateRequest{Profile: p.profile, Name: name, Slug: slug,
					Description: about, Icon: icon, Folders: paths, Board: board, Use: use, Session: session, Archived: true})
			}, outcome{
				was:    &projectsv1.Project{Name: name, Title: name},
				window: use,
				// The project exists even when other parts were refused: a board left unbound, a profile that does not work in it, or a session
				// that did not move
				said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
					undone := false
					switch listed, id := changed.GetList(), changed.GetProject(); {
					case listed == nil || id == "":
					case board != "" && unbound(listed, board, id):
						undone = true
					case use:
						undone = listed.GetActive() != id || p.session != "" && listed.GetHere() != id
					}
					return told("Made "+now.GetTitle()+".", changed.GetMessage()), undone
				},
			})
		},
	})
	return p.hub.Push(form)
}

// Opens a form for the project's name, purpose and mark that sends only what changed. With nothing changed it just closes. The form cannot
// be sent twice while the service has not answered, and stays open with its typed values when the service refused
func (p *page) edit(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Edit " + project.GetTitle(),
		Fields: []cards.Field{
			{ID: "name", Label: "Name", Value: project.GetName(), Required: true},
			{ID: "about", Label: "Purpose", Value: project.GetDescription()},
			{ID: "icon", Label: "Mark", Value: project.GetIcon(), Help: "A short mark shown before its name"},
		},
		Submit: "Save",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			var name, about, icon *string
			if text := strs.Line(values["name"]); text != project.GetName() {
				name = proto.String(text)
			}
			if text := strings.TrimSpace(values["about"]); text != project.GetDescription() {
				about = proto.String(text)
			}
			if text := strings.TrimSpace(values["icon"]); text != project.GetIcon() {
				icon = proto.String(text)
			}
			if name == nil && about == nil && icon == nil {
				return p.hub.Close(f)
			}
			return p.change(f, func(session string) (*projectsv1.ChangeResponse, error) {
				return p.service.Change(p.kit.Env.Ctx, &projectsv1.ChangeRequest{Profile: p.profile, Project: id, Name: name,
					Description: about, Icon: icon, Session: session, Archived: true})
			}, outcome{
				was: project,
				said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
					return told("Saved "+now.GetTitle()+".", changed.GetMessage()), false
				},
			})
		},
	})
	return p.hub.Push(form)
}

// Asks for the project's new name and renames the project. Keeping the current name does nothing. The question cannot be sent twice while
// the service has not answered, and stays open with its typed values when the service refused
func (p *page) rename(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	field := cards.Field{ID: "name", Label: "Name", Value: project.GetName(), Required: true, Select: true}
	return p.question("Rename", field, "Rename", func(f *cards.Form, text string) tea.Cmd {
		name := strs.Line(text)
		if name == project.GetName() {
			return p.hub.Close(f)
		}
		return p.change(f, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Change(p.kit.Env.Ctx, &projectsv1.ChangeRequest{Profile: p.profile, Project: id, Name: proto.String(name),
				Session: session, Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				return told("Renamed it "+now.GetTitle()+".", changed.GetMessage()), false
			},
		})
	})
}

// Opens a form for a folder to add to the project, with the session folder filled in, its role in the project, and whether it becomes the
// main folder. The form cannot be sent twice while the service has not answered, and stays open with its typed values when the service
// refused
func (p *page) addFolder(project *projectsv1.Project) tea.Cmd {
	id, base := project.GetId(), p.base()
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Add a folder to " + project.GetTitle(),
		Fields: []cards.Field{
			{ID: "folder", Label: "Folder", Value: p.offered(), Path: cards.PathFolder, Base: base, Required: true},
			{ID: "label", Label: "Label", Help: "The folder's role in the project, such as web"},
			{ID: "main", Label: "Main folder", Kind: cards.FieldBool, Value: "false",
				Help: "Start new project sessions and task worktrees in this folder"},
		},
		Submit: "Add",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			path, label, main := whole(base, values["folder"]), strs.Line(values["label"]), values["main"] == "true"
			return p.change(f, func(session string) (*projectsv1.ChangeResponse, error) {
				return p.service.AddFolder(p.kit.Env.Ctx, &projectsv1.FolderRequest{Profile: p.profile, Project: id, Path: path,
					Label: label, Main: main, Session: session, Archived: true})
			}, outcome{
				was: project,
				said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
					said := "Added " + fsx.Tilde(added(project, now, path)) + " to " + now.GetTitle() + "."
					if main {
						said += " It is the main folder now."
					}
					return told(said, changed.GetMessage()), false
				},
			})
		},
	})
	return p.hub.Push(form)
}

// Removes a folder picked from the project's folders after the question, leaving the folder itself on disk
func (p *page) removeFolder(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	title := "Remove a folder from " + project.GetTitle()
	return p.kit.Pick(p.hub, title, "Remove", folderChoices(project), "", func(choice tui.Choice) tea.Cmd {
		path := choice.ID
		question := cards.Question{Verb: "Remove",
			Text: "Remove " + fsx.Tilde(path) + " from " + project.GetTitle() + "? The folder stays on disk."}
		p.list.Confirm(question, func() tea.Cmd {
			return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
				return p.service.RemoveFolder(p.kit.Env.Ctx, &projectsv1.FolderRequest{Profile: p.profile, Project: id, Path: path,
					Session: session, Archived: true})
			}, outcome{
				was: project,
				said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
					return told("Took "+fsx.Tilde(path)+" out of "+now.GetTitle()+".", changed.GetMessage()), false
				},
			})
		})
		return p.hub.PopTo(p.list)
	})
}

// Makes a folder picked from the project's folders its main folder. The list opens on the current main folder, and picking it does nothing
func (p *page) setMain(project *projectsv1.Project) tea.Cmd {
	id, current := project.GetId(), mainOf(project)
	title := project.GetTitle() + " main folder"
	return p.kit.Pick(p.hub, title, "Choose", folderChoices(project), current, func(choice tui.Choice) tea.Cmd {
		if choice.ID == current {
			return nil
		}
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.MainFolder(p.kit.Env.Ctx, &projectsv1.FolderRequest{Profile: p.profile, Project: id, Path: choice.ID,
				Session: session, Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				said := fsx.Tilde(cmp.Or(mainOf(now), choice.ID)) + " is now " + now.GetTitle() + "'s main folder."
				return told(said, changed.GetMessage()), false
			},
		})
	})
}

// Picks a project folder to label with its role in the project, such as web, or to clear its label. A project with a single folder asks
// about that folder at once
func (p *page) label(project *projectsv1.Project) tea.Cmd {
	folders := project.GetFolders()
	if len(folders) == 1 {
		return p.relabel(project, folders[0])
	}
	title := "Label a folder in " + project.GetTitle()
	return p.kit.Pick(p.hub, title, "Label", folderChoices(project), "", func(choice tui.Choice) tea.Cmd {
		at := slices.IndexFunc(folders, func(folder *projectsv1.Folder) bool { return folder.GetPath() == choice.ID })
		if at < 0 {
			return nil
		}
		return p.relabel(project, folders[at])
	})
}

// Asks for a new label for the project folder, with its current label filled in, and applies it. An empty answer clears the label, and
// keeping the current label does nothing. The question cannot be sent twice while the service has not answered, and stays open with its
// typed values when the service refused
func (p *page) relabel(project *projectsv1.Project, folder *projectsv1.Folder) tea.Cmd {
	id, path := project.GetId(), folder.GetPath()
	field := cards.Field{ID: "label", Label: "Label", Value: folder.GetLabel(), Select: true, Help: "The folder's role in the project, such as web"}
	return p.question("Label for "+fsx.Tilde(path), field, "Save", func(f *cards.Form, text string) tea.Cmd {
		label := strs.Line(text)
		if label == folder.GetLabel() {
			return p.hub.Close(f)
		}
		return p.change(f, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Label(p.kit.Env.Ctx, &projectsv1.FolderRequest{Profile: p.profile, Project: id, Path: path, Label: label,
				Session: session, Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				said := fsx.Tilde(path) + " of " + now.GetTitle() + " has no label now."
				if kept := labelled(now, path, label); kept != "" {
					said = fsx.Tilde(path) + " of " + now.GetTitle() + " is labelled " + kept + " now."
				}
				return told(said, changed.GetMessage()), false
			},
		})
	})
}

// Binds a task board picked from the boards that are not bound to the project, each listed with its current project, so new tasks on that board
// link to the project afterwards
func (p *page) bind(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	var choices []tui.Choice
	for _, board := range p.bindable(project) {
		detail := board.GetSlug()
		if other := board.GetProject(); other != "" {
			detail += " · bound to " + p.titled(other)
		}
		choices = append(choices, tui.Choice{ID: board.GetSlug(), Title: cmp.Or(board.GetName(), board.GetSlug()), Detail: detail})
	}
	return p.kit.Pick(p.hub, "Bind a board to "+project.GetTitle(), "Bind", choices, "", func(choice tui.Choice) tea.Cmd {
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Bind(p.kit.Env.Ctx, &projectsv1.BindRequest{Profile: p.profile, Project: id, Board: choice.ID,
				Session: session, Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				said := "New tasks on the board " + choice.Title + " are now linked to " + now.GetTitle() + "."
				return told(said, changed.GetMessage()), unbound(changed.GetList(), choice.ID, id)
			},
		})
	})
}

// Unbinds a task board picked from those bound to the project, so new tasks on that board link to no project afterwards
func (p *page) unbind(project *projectsv1.Project) tea.Cmd {
	var choices []tui.Choice
	for _, slug := range project.GetBoards() {
		name := slug
		if at := slices.IndexFunc(p.view.GetBoards(), func(board *projectsv1.Board) bool { return board.GetSlug() == slug }); at >= 0 {
			name = cmp.Or(p.view.GetBoards()[at].GetName(), slug)
		}
		choices = append(choices, tui.Choice{ID: slug, Title: name, Detail: slug})
	}
	return p.kit.Pick(p.hub, "Unbind a board from "+project.GetTitle(), "Unbind", choices, "", func(choice tui.Choice) tea.Cmd {
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Bind(p.kit.Env.Ctx, &projectsv1.BindRequest{Profile: p.profile, Board: choice.ID, Session: session,
				Archived: true})
		}, outcome{
			was: project,
			said: func(_ *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				said := "New tasks on the board " + choice.Title + " are no longer linked to a project."
				return told(said, changed.GetMessage()), unbound(changed.GetList(), choice.ID, "")
			},
		})
	})
}

// Archives the project after the question, or deletes an archived one for good after its own
func (p *page) remove(project *projectsv1.Project) tea.Cmd {
	if project.GetArchived() {
		return p.erase(project)
	}
	return p.archive(project)
}

// Archives the project after the question: sessions in its folders are no longer in it, its boards are bound to none and no profile works
// in it any longer
func (p *page) archive(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	text := "Archive " + project.GetTitle() + "? Sessions in its folders are no longer in it"
	if len(project.GetBoards()) > 0 {
		text += ", and its boards are unbound"
	}
	text += "."
	if p.active(project) {
		text += " New sessions on " + p.named + " start in your home folder again."
	}
	p.list.Confirm(cards.Question{Text: text, Verb: "Archive"}, func() tea.Cmd {
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Archive(p.kit.Env.Ctx, &projectsv1.ArchiveRequest{Profile: p.profile, Project: id, Session: session,
				Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				return told("Archived "+now.GetTitle()+".", changed.GetMessage()), bound(changed.GetList(), id)
			},
		})
	})
	return p.hub.PopTo(p.list)
}

// Restores the archived project, so its folders are matched again
func (p *page) restore(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
		return p.service.Archive(p.kit.Env.Ctx, &projectsv1.ArchiveRequest{Profile: p.profile, Project: id, Restore: true, Session: session,
			Archived: true})
	}, outcome{
		was: project,
		said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
			return told("Restored "+now.GetTitle()+".", changed.GetMessage()), false
		},
	})
}

// Deletes the archived project for good after the question, leaving its folders and linked tasks untouched
func (p *page) erase(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	question := cards.Question{Verb: "Delete", Deletes: true,
		Text: "Permanently delete " + project.GetTitle() + "? Its folders and linked tasks will remain."}
	p.list.Confirm(question, func() tea.Cmd {
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Delete(p.kit.Env.Ctx, &projectsv1.DeleteRequest{Profile: p.profile, Project: id, Session: session,
				Archived: true})
		}, outcome{
			was: project,
			said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				return told("Deleted "+now.GetTitle()+".", changed.GetMessage()), bound(changed.GetList(), id)
			},
		})
	})
	return p.hub.PopTo(p.list)
}

// Makes the project active for the profile, or clears the active project when it is this project already. It does nothing when the
// project is archived and not active
func (p *page) toggle(project *projectsv1.Project) tea.Cmd {
	switch {
	case p.active(project):
		return p.clear(project)
	case !project.GetArchived():
		return p.use(project)
	}
	return nil
}

// Makes the profile's new sessions start in the project's main folder, and moves the focused session there, with the terminal when it
// works where the session does. With no focused session only the terminal moves there. A session the answer shows elsewhere did not move,
// and that is reported as a failure
func (p *page) use(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
		return p.service.Use(p.kit.Env.Ctx, &projectsv1.UseRequest{Profile: p.profile, Project: id, Session: session, Archived: true})
	}, outcome{
		was:    project,
		window: true,
		said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
			said := "Working in " + now.GetTitle() + ": new sessions start in " + fsx.Tilde(mainOf(now)) + "."
			if gone(now) {
				// New sessions cannot start in a main folder gone from this computer, and the service message after this explains that
				said = "Working in " + now.GetTitle() + "."
			}
			listed := changed.GetList()
			return told(said, changed.GetMessage()), listed != nil && p.session != "" && listed.GetHere() != id
		},
	})
}

// Makes the profile's new sessions start in the home folder again, and leaves the project it worked in unchanged
func (p *page) clear(project *projectsv1.Project) tea.Cmd {
	return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
		return p.service.Use(p.kit.Env.Ctx, &projectsv1.UseRequest{Profile: p.profile, Session: session, Archived: true})
	}, outcome{
		was: project,
		said: func(_ *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
			return told("New sessions start in your home folder again.", changed.GetMessage()), false
		},
	})
}

// Moves the focused session into the project's main folder, with the terminal when it works where the session does, while new sessions
// keep starting where they did. It does nothing when the session cannot move there: with no focused session, for an archived project, or
// when the session works in it already
func (p *page) enter(project *projectsv1.Project) tea.Cmd {
	if !p.enters(project) {
		return nil
	}
	id := project.GetId()
	return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
		return p.service.Enter(p.kit.Env.Ctx, &projectsv1.EnterRequest{Profile: p.profile, Project: id, Session: session, Archived: true})
	}, outcome{
		was:      project,
		entering: true,
		// The service message explains what the move did besides changing the session's working folder. A session already in one of the
		// project's folders stays
		said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
			said := "This session works in " + now.GetTitle() + " now, in " + fsx.Tilde(changed.GetFolder()) + "."
			if changed.GetFolder() == "" {
				folder := cmp.Or(changed.GetList().GetFolder(), mainOf(now))
				said = "This session works in " + now.GetTitle() + " already, in " + fsx.Tilde(folder) + "."
			}
			return told(said, changed.GetMessage()), false
		},
	})
}
