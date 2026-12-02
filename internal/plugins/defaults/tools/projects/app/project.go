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
)

// What the screen makes of a change once the service made it
type outcome struct {
	// Project as the row showed it before the change, which what was done is said of when the answer does not list it
	was *projectsv1.Project
	// The window moves into the main folder of the project when no chat with a session is in front, as the profile works in it from now on
	window bool
	// The change is a move of the chat in front, so it is not sent again as from no chat once that chat's session is gone
	entering bool
	// What was done, said of the project as the answer lists it with what more the service said, and whether the answer shows part of it
	// left undone, which is then said as a failure
	said func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool)
}

// Makes a change through the call, handed the session of the chat in front to send, saying meanwhile that it is being saved, then shows
// what the service answered. One change goes at a time, so a key pressed again while one is in flight does nothing. A form the change is
// sent from takes no second send, and stays open with what was typed when the service refused the change; a refusal is said along the
// bottom and the projects are read again, as a change refused part way may have changed them. A change refused because the chat's session
// is gone, such as deleted from another window, is sent again as from no chat, but for a move of that chat
func (p *page) change(form *cards.Form, call func(session string) (*projectsv1.ChangeResponse, error), after outcome) tea.Cmd {
	if p.saving {
		return nil
	}
	p.saving = true
	if form != nil {
		form.SetBusy(true)
	}
	p.hub.Busy("Saving…")
	session := p.session
	return tui.Async(func() func() tea.Cmd {
		changed, err := call(session)
		lost := p.lost(session, err)
		if lost && !after.entering {
			changed, err = call("")
		}
		// Whether the main folder of the project changed is a folder of this computer, looked at here off the UI loop for a change that
		// moves the window there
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
				return tea.Batch(p.hub.Fail("The session of this chat is gone, such as deleted from another window, so nothing moved into "+
					after.was.GetTitle()+"."), p.load(nil))
			case err != nil:
				return tea.Batch(p.hub.Fail(strs.Full(tui.Reason(err))), p.load(nil))
			}
			return p.applied(form, changed, after, there)
		}
	})
}

// Id of the project a change was made to: the one the service answered, else the one of the row it was made from
func (o outcome) id(changed *projectsv1.ChangeResponse) string {
	return cmp.Or(changed.GetProject(), o.was.GetId())
}

// Project a change was made to as the service answered it, else as its row showed it before the change
func (o outcome) now(changed *projectsv1.ChangeResponse) *projectsv1.Project {
	if now := find(changed.GetList(), o.id(changed)); now != nil {
		return now
	}
	return o.was
}

// What follows a change the service made: the rows as it answered them with the cursor on the project changed, the form the change was
// sent from closed, the window moved into the main folder where asked with no chat in front, and what was done said with what more the
// service said of it, as a failure when part of it was left undone or the window could not move. A chat in front whose session moved takes
// the window with it as it does for every move of its session, once its session's state says where it works, so the window is not moved
// here a second time. There says whether the main folder is a folder of this computer, as looked at off the UI loop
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

// What the screen says of a change, with what more the service said of it after it as a sentence of its own
func told(said, more string) string {
	if more = strs.Line(more); more != "" {
		return said + " " + strs.Full(more)
	}
	return said
}

// Whether the boards of tasks as answered show the board not bound to the project of the id it was to be bound to; false for a board the
// answer does not list, of which nothing can be told
func unbound(listed *projectsv1.ListResponse, board, id string) bool {
	boards := listed.GetBoards()
	at := slices.IndexFunc(boards, func(each *projectsv1.Board) bool { return strings.EqualFold(each.GetSlug(), board) })
	return at >= 0 && boards[at].GetProject() != id
}

// Whether the boards of tasks as answered show a board still bound to the project of the id
func bound(listed *projectsv1.ListResponse, id string) bool {
	return slices.ContainsFunc(listed.GetBoards(), func(board *projectsv1.Board) bool { return board.GetProject() == id })
}

// Moves the window into the folder, as the worktrees screen moves it into a worktree and a chat with its session. A folder that is none of
// this computer's, as for a server on another one, is not entered and nothing is said of it, as a chat says nothing then; a window that
// could not enter a folder of this computer stays where it was. There says whether the folder is one of this computer's, looked at off the
// UI loop before. Why, as sentences to add to what was done, empty when it moved or stays for a folder elsewhere
func moveWindow(kit *tui.Kit, folder string, there bool) string {
	if !there {
		return ""
	}
	if err := kit.Move(folder); err != nil {
		return "This window could not move into " + folder + ". " + strs.Full(err.Error())
	}
	return ""
}

// Opens a long list of choices of a form's field in a picker, what each means beside it, the one chosen kept in the field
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

// Folder the chat in front works in, else the window's: what a folder typed as a relative path is read from
func (p *page) base() string {
	return cmp.Or(p.view.GetFolder(), p.kit.Env.WorkDir())
}

// Who works in the folder a relative folder is read from, as a text names them: this chat, else this window
func (p *page) whose() string {
	if p.view.GetFolder() != "" {
		return "this chat"
	}
	return "this window"
}

// Folder a form offers to add, the chat's own, else the window's, as a person reads it; none where it can't be a folder of a project: the
// home folder, a folder that holds it, or the top of a disk. Made again only once the folder it is made of changed, as the list asks while
// it has no rows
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

// Whole path of a folder as typed: trimmed, a leading ~ standing for the home folder, a relative one joined to the base folder, the one its
// field completed it from, and cleaned; empty for none. One that starts ~name, the home folder of that person, goes as typed for the
// service to write out
func whole(base, text string) string {
	if text = strings.TrimSpace(text); text == "" {
		return ""
	}
	if text = fsx.ExpandHome(text); !filepath.IsAbs(text) && !strings.HasPrefix(text, "~") {
		text = filepath.Join(base, text)
	}
	return filepath.Clean(text)
}

// Whole paths of the folders as typed, separated as PATH separates its folders, each relative one joined to the base folder, the empty ones
// left out
func split(base, text string) []string {
	var paths []string
	for _, part := range strings.Split(text, string(os.PathListSeparator)) {
		if path := whole(base, part); path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

// The project's folders to pick one of, the main one first, each as a person reads it with what it is to the project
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

// Folder a change added to the project, as the service kept it, its links resolved; the folder as typed when the answer does not show it
func added(was, now *projectsv1.Project, typed string) string {
	for _, folder := range now.GetFolders() {
		if !slices.ContainsFunc(was.GetFolders(), func(old *projectsv1.Folder) bool { return old.GetPath() == folder.GetPath() }) {
			return folder.GetPath()
		}
	}
	return typed
}

// Label of the project's folder of the path as the service kept it; the label given when the answer does not show the folder
func labelled(project *projectsv1.Project, path, given string) string {
	folders := project.GetFolders()
	if at := slices.IndexFunc(folders, func(folder *projectsv1.Folder) bool { return folder.GetPath() == path }); at >= 0 {
		return folders[at].GetLabel()
	}
	return given
}

// The form of a new project: its name, its folders with the chat's own filled in, what it is for, and behind more the board of tasks bound
// to it, its mark and its slug; then whether the profile works in it at once, the chat in front and the window moving into it. It takes no
// second send while the service has not answered, and stays open with what was typed when the service refused
func (p *page) create() tea.Cmd {
	base := p.base()
	fields := []cards.Field{
		{ID: "name", Label: "Name", Required: true, Help: "What you call it, such as Payments"},
		{ID: "folders", Label: "Folders", Value: p.offered(), Path: cards.PathFolder, Base: base, Required: true,
			Help: "Folders separated by " + string(os.PathListSeparator) + "; the first is the main folder, and one that is no whole " +
				"path is read in the folder " + p.whose() + " works in"},
		{ID: "about", Label: "What it is for", Help: "One line on what the project is for"},
	}
	if boards := p.view.GetBoards(); len(boards) > 0 {
		choices := []cards.Choice{{Value: "", Label: "none"}}
		for _, board := range boards {
			choice := cards.Choice{Value: board.GetSlug(), Label: cmp.Or(board.GetName(), board.GetSlug())}
			if other := board.GetProject(); other != "" {
				choice.Meaning = "Bound to " + p.titled(other) + " now"
			}
			choices = append(choices, choice)
		}
		fields = append(fields, cards.Field{ID: "board", Label: "Board", Kind: cards.FieldChoice, Choices: choices, More: true,
			Help: "A board of the task board whose new tasks are linked to it"})
	}
	fields = append(fields,
		cards.Field{ID: "icon", Label: "Mark", More: true, Help: "A short mark shown before its name, such as an emoji"},
		cards.Field{ID: "slug", Label: "Slug", More: true, Help: "Short name commands and branches use, made from the name when empty"},
		cards.Field{ID: "use", Label: "Work in it now", Kind: cards.FieldBool, Value: "true", Help: p.moves(nil)})
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New project",
		Intro:  []string{"A project is a named group of folders. A session working in one of its folders is in the project."},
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
				// The project is made whatever else was refused: a board left unbound, the profile not working in it, or the chat not moved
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

// The form of the project's name, what it is for and its mark, sending only what changed; nothing changed closes it. It takes no second send
// while the service has not answered, and stays open with what was typed when the service refused
func (p *page) edit(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Edit " + project.GetTitle(),
		Fields: []cards.Field{
			{ID: "name", Label: "Name", Value: project.GetName(), Required: true, Help: "What you call it, such as Payments"},
			{ID: "about", Label: "What it is for", Value: project.GetDescription(), Help: "One line on what the project is for"},
			{ID: "icon", Label: "Mark", Value: project.GetIcon(), Help: "A short mark shown before its name, such as an emoji"},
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

// Asks the project's new name and gives it to the project; the name it has already does nothing. The question takes no second send while
// the service has not answered, and stays open with what was typed when the service refused
func (p *page) rename(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	field := cards.Field{ID: "name", Label: "Name", Value: project.GetName(), Required: true, Select: true,
		Help: "What you call it, such as Payments"}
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

// The form of a folder to add to the project, the chat's own filled in, with what it is to the project and whether it becomes the main
// folder. It takes no second send while the service has not answered, and stays open with what was typed when the service refused
func (p *page) addFolder(project *projectsv1.Project) tea.Cmd {
	id, base := project.GetId(), p.base()
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Add a folder to " + project.GetTitle(),
		Fields: []cards.Field{
			{ID: "folder", Label: "Folder", Value: p.offered(), Path: cards.PathFolder, Base: base, Required: true,
				Help: "A whole path, such as ~/code/site, or one relative to the folder " + p.whose() + " works in"},
			{ID: "label", Label: "Label", Help: "What the folder is to the project, such as web"},
			{ID: "main", Label: "Main folder", Kind: cards.FieldBool, Value: "false",
				Help: "The folder its sessions and task worktrees start in from now on"},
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

// Takes a folder picked from the project's out of it after the question, the folder itself left as it is
func (p *page) removeFolder(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	title := "Remove a folder of " + project.GetTitle()
	return p.kit.Pick(p.hub, title, "Remove", folderChoices(project), "", func(choice tui.Choice) tea.Cmd {
		path := choice.ID
		question := cards.Question{Verb: "Remove",
			Text: "Take " + fsx.Tilde(path) + " out of " + project.GetTitle() + "? The folder itself stays."}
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

// Makes a folder picked from the project's its main folder, the main one in hand as the list opens; the main one picked does nothing
func (p *page) setMain(project *projectsv1.Project) tea.Cmd {
	id, current := project.GetId(), mainOf(project)
	title := "Main folder of " + project.GetTitle()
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
				said := fsx.Tilde(cmp.Or(mainOf(now), choice.ID)) + " is the main folder of " + now.GetTitle() + " now."
				return told(said, changed.GetMessage()), false
			},
		})
	})
}

// Gives a folder picked from the project's what it is to the project, such as web, or no label; a project of one folder is asked of that
// folder at once
func (p *page) label(project *projectsv1.Project) tea.Cmd {
	folders := project.GetFolders()
	if len(folders) == 1 {
		return p.relabel(project, folders[0])
	}
	title := "Label a folder of " + project.GetTitle()
	return p.kit.Pick(p.hub, title, "Label", folderChoices(project), "", func(choice tui.Choice) tea.Cmd {
		at := slices.IndexFunc(folders, func(folder *projectsv1.Folder) bool { return folder.GetPath() == choice.ID })
		if at < 0 {
			return nil
		}
		return p.relabel(project, folders[at])
	})
}

// Asks the label of the project's folder, the one it has filled in, and gives it to the folder; nothing typed takes its label away, and the
// label it has already does nothing. The question takes no second send while the service has not answered, and stays open with what was
// typed when the service refused
func (p *page) relabel(project *projectsv1.Project, folder *projectsv1.Folder) tea.Cmd {
	id, path := project.GetId(), folder.GetPath()
	field := cards.Field{ID: "label", Label: "Label", Value: folder.GetLabel(), Select: true,
		Help: "What the folder is to the project, such as web; nothing for no label"}
	return p.question("Label of "+fsx.Tilde(path), field, "Save", func(f *cards.Form, text string) tea.Cmd {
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

// Binds a board of tasks picked from those not bound to the project yet to it, each with the project it is bound to now, so the board's new
// tasks are linked to it from then on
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
				said := "New tasks of the board " + choice.Title + " are linked to " + now.GetTitle() + " now."
				return told(said, changed.GetMessage()), unbound(changed.GetList(), choice.ID, id)
			},
		})
	})
}

// Binds a board of tasks picked from those bound to the project to none, so the board's new tasks are linked to no project from then on
func (p *page) unbind(project *projectsv1.Project) tea.Cmd {
	var choices []tui.Choice
	for _, slug := range project.GetBoards() {
		name := slug
		if at := slices.IndexFunc(p.view.GetBoards(), func(board *projectsv1.Board) bool { return board.GetSlug() == slug }); at >= 0 {
			name = cmp.Or(p.view.GetBoards()[at].GetName(), slug)
		}
		choices = append(choices, tui.Choice{ID: slug, Title: name, Detail: slug})
	}
	return p.kit.Pick(p.hub, "Unbind a board of "+project.GetTitle(), "Unbind", choices, "", func(choice tui.Choice) tea.Cmd {
		return p.change(nil, func(session string) (*projectsv1.ChangeResponse, error) {
			return p.service.Bind(p.kit.Env.Ctx, &projectsv1.BindRequest{Profile: p.profile, Board: choice.ID, Session: session,
				Archived: true})
		}, outcome{
			was: project,
			said: func(_ *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
				said := "New tasks of the board " + choice.Title + " are linked to no project now."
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
		text += " New sessions of " + p.named + " start in your home folder again."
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

// Brings the archived project back, its folders matched again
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

// Deletes the archived project for good after the question, its folders and the tasks linked to it left as they are
func (p *page) erase(project *projectsv1.Project) tea.Cmd {
	id := project.GetId()
	question := cards.Question{Verb: "Delete", Deletes: true,
		Text: "Delete " + project.GetTitle() + " for good? Its folders and the tasks linked to it stay."}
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

// Has the profile work in the project, or in none when it works in it already; nothing for an archived project
func (p *page) toggle(project *projectsv1.Project) tea.Cmd {
	switch {
	case p.active(project):
		return p.clear(project)
	case !project.GetArchived():
		return p.use(project)
	}
	return nil
}

// Has the profile's new sessions start in the main folder of the project, and moves the chat in front there, and the window with it when
// it works where the chat does; with no chat in front the window moves there alone. A chat the answer shows elsewhere did not move, which
// is said as a failure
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
				// A main folder gone from this computer starts no session, which the service says after this
				said = "Working in " + now.GetTitle() + "."
			}
			listed := changed.GetList()
			return told(said, changed.GetMessage()), listed != nil && p.session != "" && listed.GetHere() != id
		},
	})
}

// Has the profile's new sessions start in the home folder again, the project it worked in left as it is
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

// Moves the chat in front into the main folder of the project, and the window with it when it works where the chat does, new sessions
// starting where they did; nothing where it can't move there, with no chat in front, an archived project or a chat that works in it already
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
		// The service says what the move did besides where the chat works now, which this says; a chat in a folder of the project already
		// stays where it works
		said: func(now *projectsv1.Project, changed *projectsv1.ChangeResponse) (string, bool) {
			said := "This chat works in " + now.GetTitle() + " now, in " + fsx.Tilde(changed.GetFolder()) + "."
			if changed.GetFolder() == "" {
				folder := cmp.Or(changed.GetList().GetFolder(), mainOf(now))
				said = "This chat works in " + now.GetTitle() + " already, in " + fsx.Tilde(folder) + "."
			}
			return told(said, changed.GetMessage()), false
		},
	})
}
