package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	worktreesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// worktreeContext is the keymap context for the worktree list
const worktreeContext = "worktree"

var worktreeKeys = []keys.Action{
	{ID: "worktree.restore", Context: worktreeContext, Label: "restore", Doc: "Make the highlighted archived worktree again", Default: []string{"enter"}},
	{ID: "worktree.preview", Context: worktreeContext, Label: "preview", Doc: "Show what a prune would delete, without deleting it", Default: []string{"d"}},
	{ID: "worktree.prune", Context: worktreeContext, Label: "prune", Doc: "Delete the worktrees and merged branches without unsaved work", Default: []string{"p"}},
}

// ActiveTrees tracks worktrees opened or created for the current terminal session.
type ActiveTrees interface {
	Made(*worktreesv1.Tree)
	Active() *worktreesv1.Tree
}

type screens struct {
	trees ActiveTrees
}

func Register(registry *app.Registry, trees ActiveTrees) {
	registry.Register(screens{trees: trees})
}

// handlers maps each /worktree subcommand to the handler it runs
var handlers = map[string]string{"": "status", "status": "status", "show": "status", "prune": "prune", "gc": "prune", "clean": "prune",
	"list": "list", "ls": "list", "new": "new", "add": "new", "create": "new"}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	service := worktreesv1connect.NewWorktreeServiceClient(conn)
	stores := sessionsv1connect.NewSessionServiceClient(conn)
	return []tui.Screen{{
		ID:      "worktree",
		Group:   tui.GroupAbilities,
		Order:   110,
		Title:   "Worktrees",
		Short:   "Create, list and clean up git worktrees",
		Slash:   []string{"worktree"},
		Usage:   "[new [name]|list|prune [--dry-run]]",
		Actions: worktreeKeys,
		Where:   map[string]string{worktreeContext: "worktrees"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			w := &worktree{kit: kit, service: service, sessions: stores, trees: s.trees}
			if shown, ok := kit.Focused().(tui.Sessioned); ok {
				w.session, w.profile = shown.Session(), shown.Profile()
			}
			return w.run(argument)
		},
	}}
}

// worktree is the worktree list for the focused session repository
type worktree struct {
	kit      *tui.Kit
	service  worktreesv1connect.WorktreeServiceClient
	sessions sessionsv1connect.SessionServiceClient
	trees    ActiveTrees
	session  string
	// profile is the session profile, which requests about the session include
	profile string
	hub     *cards.Hub
	list    *cards.List
	// cwd is the session working folder, or the terminal folder when the session has no folder. It is read once
	cwd   string
	audit *worktreesv1.AuditResponse
	// Whether the folder is in a git repository, known once it was checked
	repo   bool
	loaded bool
	err    error
	rows   []entry
	// noted counts the in-flight work notes under the list, so a read on user request clears only its own note
	noted int
	// reads returns the context for reads made while the list is on screen. That context ends when the list leaves. dropped reports
	// whether a read stopped because the list left, so the list reads again once it is back
	reads   func() context.Context
	dropped bool
}

// entry is one list row: a worktree under .worktrees, a worktree registered elsewhere, or a worktree archive
type entry struct {
	tree     *worktreesv1.TreeRecord
	external *worktreesv1.ExternalTree
	archive  *worktreesv1.Archive
}

// Subcommand and the rest of the argument
func split(argument string) (string, string) {
	argument = strings.TrimSpace(argument)
	at := strings.IndexFunc(argument, unicode.IsSpace)
	if at < 0 {
		return strings.ToLower(argument), ""
	}
	return strings.ToLower(argument[:at]), strings.TrimSpace(argument[at:])
}

// Whether a prune is a dry run
func dry(rest string) bool {
	rest = strings.ToLower(rest)
	if strings.Contains(rest, "--dry-run") {
		return true
	}
	for _, word := range strings.Fields(rest) {
		if word == "-n" {
			return true
		}
	}
	return false
}

// Opens the list, then runs what the subcommand asks over it
func (w *worktree) run(argument string) tea.Cmd {
	sub, rest := split(argument)
	handler, known := handlers[sub]
	open := w.open()
	return w.load(open, func() tea.Cmd {
		switch {
		case !known:
			return w.hub.Fail("Unknown /worktree command: " + sub + ". Use /worktree new <name>, /worktree list, or /worktree prune --dry-run.")
		case !w.repo:
			// The list says the folder is in no repository
			return nil
		case handler == "list":
			return w.listed()
		case handler == "new" && rest != "":
			return w.create(rest)
		case handler == "new":
			return w.ask()
		case handler == "prune" && dry(rest):
			return w.prune(true)
		case handler == "prune":
			w.list.Confirm(prunes, func() tea.Cmd { return w.prune(false) })
		}
		return nil
	})
}

func (w *worktree) open() tea.Cmd {
	t := w.kit.Env.Theme
	w.list = cards.NewList(w.kit.Env, cards.ListSpec{
		Title:   "Worktrees",
		Glyph:   t.Glyphs.Jobs,
		Key:     "worktree:" + w.session,
		Context: worktreeContext,
		Shared:  []string{cards.HubContext},
		Primary: "worktree.restore",
		Status:  w.status,
		Columns: []render.Column{{}, {}, {}},
		Rows: func() [][]string {
			active := w.trees.Active()
			rows := make([][]string, len(w.rows))
			for i, e := range w.rows {
				rows[i] = w.cells(e, active)
			}
			return rows
		},
		Group: func(i int) string {
			switch e := w.rows[i]; {
			case e.tree != nil:
				return "Worktrees"
			case e.external != nil:
				return "Elsewhere"
			}
			return "Archived"
		},
		Detail: func(i int) []string { return w.detail(w.rows[i]) },
		Empty:  w.empty,
		Free:   map[string]bool{"hub.add": true, "worktree.preview": true, "worktree.prune": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if !w.repo {
				return nil
			}
			var out []wm.Hint
			if i >= 0 && i < len(w.rows) && w.rows[i].archive != nil {
				out = append(out, wm.Hint{Action: "worktree.restore"})
			}
			out = append(out, wm.Hint{Action: "hub.add"})
			if len(w.audit.GetTrees()) > 0 || len(w.audit.GetBranches()) > 0 {
				out = append(out, wm.Hint{Action: "worktree.preview"}, wm.Hint{Action: "worktree.prune"})
			}
			return out
		},
		OnFocus: func(*cards.List) tea.Cmd { return w.back() },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"worktree.restore": func(_ *cards.List, i int) tea.Cmd {
				if archive := w.rows[i].archive; archive != nil {
					return w.restore(archive)
				}
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if !w.repo {
					return nil
				}
				return w.ask()
			},
			"worktree.preview": func(*cards.List, int) tea.Cmd {
				if !w.repo {
					return nil
				}
				return w.prune(true)
			},
			"worktree.prune": func(l *cards.List, _ int) tea.Cmd {
				if !w.repo {
					return nil
				}
				l.Confirm(prunes, func() tea.Cmd { return w.prune(false) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return w.reread() },
		},
	})
	w.list.ToggleDetail()
	w.hub = w.kit.Hub(w.list.Key(), w.list)
	w.reads = w.kit.While(w.hub)
	return w.kit.WM.ShowOverlay(w.hub)
}

// Reads the worktrees again once the list is back on screen after a read was dropped because it had left
func (w *worktree) back() tea.Cmd {
	if !w.dropped {
		return nil
	}
	w.dropped = false
	return w.load(nil, nil)
}

// status returns the list's trailer: the repository and the worktree the session works in, or that the folder is not in a repository.
func (w *worktree) status() string {
	switch {
	case !w.loaded || w.err != nil:
		return ""
	case !w.repo:
		return "Not inside a git repository"
	}
	status := w.audit.GetRepo() + " · this session works in "
	active := w.trees.Active()
	if active == nil {
		return status + "the repository"
	}
	status += filepath.Base(active.GetPath())
	if branch := active.GetBranch(); branch != "" {
		status += " on " + branch
	}
	return status
}

// empty returns the list's static text while it has no rows: the loading text beside a spinner, the kit's failed text, or its empty text.
func (w *worktree) empty() string {
	return tui.Waiting(w.loaded, w.err, "No worktrees yet.")
}

// Says under the list that work is in flight, beside a spinner until its answer says how it went
func (w *worktree) busy(text string) {
	w.noted++
	w.hub.Busy(text)
}

// reread reads the worktrees again because the user asked, with a spinner in the hub's foot until they arrive unless other work in flight
// already shows a spinner. A failed read raises its reason as a toast.
func (w *worktree) reread() tea.Cmd {
	if w.hub.Waiting() {
		return w.load(nil, nil)
	}
	w.busy("Reading the worktrees...")
	mine := w.noted
	return w.read(nil, nil, func() {
		if w.noted == mine && w.hub.Waiting() {
			w.hub.Quiet()
		}
	})
}

// here reports whether the worktree at path is the active worktree from the last list read, where the session works
func here(active *worktreesv1.Tree, path string) bool {
	return active != nil && filepath.Clean(active.GetPath()) == filepath.Clean(path)
}

// cells returns the row cells: the name, the branch and the state, which marks the worktree where the session works
func (w *worktree) cells(e entry, active *worktreesv1.Tree) []string {
	t := w.kit.Env.Theme
	switch {
	case e.tree != nil:
		state := render.Good("Holds work", t)
		switch {
		case here(active, e.tree.GetPath()):
			state = render.Cool("This session works here", t)
		case strings.HasPrefix(e.tree.GetVerdict(), "reap"):
			state = render.Dim("Can be pruned", t)
		}
		return []string{e.tree.GetName(), render.Dim(e.tree.GetBranch(), t), state}
	case e.external != nil:
		state := ""
		switch {
		case here(active, e.external.GetPath()):
			state = render.Cool("This session works here", t)
		case e.external.GetMissing():
			state = render.Warm("Folder is gone", t)
		case e.external.GetLocked():
			state = render.Dim("Locked", t)
		}
		return []string{e.external.GetPath(), render.Dim(e.external.GetBranch(), t), state}
	}
	return []string{e.archive.GetName(), render.Dim(e.archive.GetBranch(), t), render.Dim("Archived "+strs.When(e.archive.GetCreated().AsTime()), t)}
}

// Lines under the list about a row: where it is, how old and large, and why it holds work or can go
func (w *worktree) detail(e entry) []string {
	t := w.kit.Env.Theme
	switch {
	case e.tree != nil:
		lines := []string{e.tree.GetPath()}
		facts := []string{strs.Rounded(time.Duration(e.tree.GetAgeDays()*float64(24*time.Hour))) + " old"}
		if e.tree.SizeMb != nil {
			facts = append(facts, strs.Size(float64(e.tree.GetSizeMb())*1024*1024))
		}
		if n := len(e.tree.GetUntracked()); n > 0 {
			facts = append(facts, strs.Count(n, "untracked file"))
		}
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
		if reason := e.tree.GetReason(); reason != "" {
			lines = append(lines, strs.Full(reason))
		}
		return lines
	case e.external != nil && e.external.GetMissing():
		return []string{e.external.GetPath(), render.Warm("Its folder is gone, and git still lists it. A prune makes git forget it.", t)}
	case e.external != nil:
		return []string{e.external.GetPath(), "Registered outside .worktrees, so a prune never touches it."}
	}
	lines := []string{"An archive of the worktree " + e.archive.GetName() + ". Restoring makes the worktree again."}
	if reason := e.archive.GetReason(); reason != "" {
		lines = append(lines, strs.Full("Archived because "+reason))
	}
	if path := e.archive.GetPath(); path != "" {
		lines = append(lines, render.Dim("Was in "+path, t))
	}
	if n := len(e.archive.GetSkipped()); n > 0 {
		lines = append(lines, render.Warm(strs.Count(n, "large untracked file")+" did not fit in the archive and will be missing.", t))
	}
	return lines
}

// Checks the folder, then reads its worktrees. First runs before the read when given, then after it once the worktrees are in
func (w *worktree) load(first tea.Cmd, then func() tea.Cmd) tea.Cmd { return w.read(first, then, nil) }

// read checks the folder, then reads its worktrees. First runs before the read when given, settled runs on the UI loop once the read
// answered for any outcome, and then runs after it once the worktrees are in. The folder read before, otherwise the terminal's
// folder, is taken on the UI loop as the read starts. A failed read raises its reason as a toast on a read the user asked for, which
// passes settled, and on the first failure after a good read.
func (w *worktree) read(first tea.Cmd, then func() tea.Cmd, settled func()) tea.Cmd {
	cwd, window := w.cwd, w.kit.Env.WorkDir()
	// A read for the list ends with the list leaving the screen. One made before the list is there runs with the app
	ctx := w.kit.Env.Ctx
	if w.reads != nil {
		ctx = w.reads()
	}
	return tea.Batch(first, tui.Async(func() func() tea.Cmd {
		if cwd == "" {
			cwd = w.folder(window)
		}
		status, err := w.service.Status(ctx, &worktreesv1.StatusRequest{Directory: cwd})
		var audit *worktreesv1.AuditResponse
		if err == nil && status.GetRepo() != "" {
			audit, err = w.service.Audit(ctx, &worktreesv1.AuditRequest{Directory: cwd, Profile: w.profile})
		}
		return func() tea.Cmd {
			// The list left the screen while its worktrees were read: the read stopped with the list and its answer does not count, so the
			// worktrees are read again once the list is back
			if ctx.Err() != nil {
				w.dropped = true
				if settled != nil {
					settled()
				}
				return nil
			}
			told := err != nil && (w.err == nil || settled != nil)
			w.cwd, w.err, w.loaded = cwd, err, true
			if err == nil {
				w.repo, w.audit = status.GetRepo() != "", audit
				w.rows = w.rows[:0]
				for _, tree := range audit.GetTrees() {
					w.rows = append(w.rows, entry{tree: tree})
				}
				for _, external := range audit.GetExternal() {
					w.rows = append(w.rows, entry{external: external})
				}
				for _, archive := range audit.GetArchives() {
					w.rows = append(w.rows, entry{archive: archive})
				}
			}
			w.list.Refresh()
			if settled != nil {
				settled()
			}
			switch {
			case told:
				return w.hub.Fail(lang.Reason(err))
			case then != nil && err == nil:
				return then()
			}
			return nil
		}
	}))
}

// folder returns the session working folder, otherwise the terminal folder from when the read started. It runs off the UI loop
func (w *worktree) folder(window string) string {
	if w.session != "" {
		// The request asks for the session record only, because reading the full session reads every message in it
		if got, err := w.sessions.Resolve(w.kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: w.session, Profile: w.profile}); err == nil &&
			got.GetSession().GetDirectory() != "" {
			return got.GetSession().GetDirectory()
		}
	}
	return window
}

// Question asked before a prune
var prunes = cards.Question{Text: "Delete the worktrees and merged branches without unsaved work? Worktrees with unsaved work are kept.", Verb: "Prune",
	Deletes: true}

// page pushes a page of lines over the list, which the page wraps to its width.
func (w *worktree) page(title string, lines []string) tea.Cmd {
	return w.hub.Push(cards.NewPage(w.kit.Env, cards.PageSpec{Title: title, Key: "worktree:" + w.session + ":" + title,
		Lines: func(int) []string { return lines }}))
}

// preview pushes a page over the list that shows what a prune would do, and binds the prune key on that page to the prune itself
func (w *worktree) preview(lines []string) tea.Cmd {
	title := "Prune preview"
	return w.hub.Push(cards.NewPage(w.kit.Env, cards.PageSpec{
		Title:   title,
		Key:     "worktree:" + w.session + ":" + title,
		Lines:   func(int) []string { return lines },
		Context: worktreeContext,
		Hints:   func(*cards.Page) []wm.Hint { return []wm.Hint{{Action: "worktree.prune"}} },
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"worktree.prune": func(p *cards.Page) tea.Cmd {
				p.Confirm(prunes, func() tea.Cmd { return tea.Batch(w.hub.Close(p), w.prune(false)) })
				return nil
			},
		},
	}))
}

// listed shows the git worktree list on a page
func (w *worktree) listed() tea.Cmd {
	if !w.repo {
		return nil
	}
	w.busy("Reading git's worktree list...")
	cwd := w.cwd
	return tui.Call(w.hub, func() (*worktreesv1.ListResponse, error) {
		return w.service.List(w.kit.Env.Ctx, &worktreesv1.ListRequest{Directory: cwd})
	}, func(listed *worktreesv1.ListResponse) tea.Cmd {
		if len(listed.GetLines()) == 0 {
			return w.hub.Say("git did not list any worktrees.", cards.NoteInfo)
		}
		w.hub.Quiet()
		return w.page("As git lists them", listed.GetLines())
	})
}

// Asks the name of a worktree to add, a made up one when left empty
func (w *worktree) ask() tea.Cmd {
	var form *cards.Form
	form = cards.NewForm(w.kit.Env, cards.FormSpec{
		Title: "Add a worktree",
		Intro: []string{"Create a worktree for " + strs.Line(term.StripToolMetadata(term.SanitizeDisplay(w.audit.GetRepo()))) +
			" on a new branch and move this session into it."},
		Fields: []cards.Field{{ID: "name", Label: "Name",
			Help: "Name for the worktree and its branch."}},
		Submit: "Add",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(w.hub.Close(form), w.create(strings.TrimSpace(values["name"])))
		},
	})
	return w.hub.Push(form)
}

// create makes a worktree in the session repository and moves the session and the terminal into it. When the session cannot enter the
// worktree, create settles the worktree again. A page shows what happened
func (w *worktree) create(name string) tea.Cmd {
	w.busy("Making the worktree...")
	cwd := w.cwd
	return tui.Async(func() func() tea.Cmd {
		ctx := w.kit.Env.Ctx
		created, err := w.service.Create(ctx, &worktreesv1.CreateRequest{Directory: cwd, Name: name, Pid: int64(os.Getpid()), Profile: w.profile})
		if err != nil {
			return func() tea.Cmd { return w.hub.Fail("Could not make the worktree. " + strs.Full(lang.Reason(err))) }
		}
		if created.GetRepo() == "" {
			return func() tea.Cmd { return w.hub.Fail("Open a Git repository before creating a worktree.") }
		}
		lines := created.GetLines()
		tree := created.GetTree()
		if tree == nil {
			return func() tea.Cmd {
				w.hub.Quiet()
				return w.page("Add a worktree", lines)
			}
		}
		entered, err := w.service.Enter(ctx, &worktreesv1.EnterRequest{SessionId: w.session, Tree: tree, Profile: w.profile})
		if err != nil {
			// The failure is a toast, and the page shows what git and the tidying up printed
			said := "The worktree was made, but this session could not move into it. " + strs.Full(lang.Reason(err))
			// The list selects a worktree that the tidying up left in place, so the user can prune it
			kept := true
			if settled, err := w.service.Settle(ctx, &worktreesv1.SettleRequest{Tree: tree, Pid: int64(os.Getpid()), Profile: w.profile}); err == nil {
				lines = append(lines, settled.GetLines()...)
				kept = !settled.GetGone()
			} else {
				said += " The worktree was not tidied up. " + strs.Full(lang.Reason(err))
			}
			return func() tea.Cmd {
				w.hub.Quiet()
				return tea.Batch(w.page("Add a worktree", lines), w.hub.Fail(said), w.load(nil, func() tea.Cmd {
					for i, row := range w.rows {
						if kept && row.tree != nil && row.tree.GetPath() == tree.GetPath() {
							w.list.Select(i)
						}
					}
					return nil
				}))
			}
		}
		lines = append(lines, entered.GetLines()...)
		return func() tea.Cmd {
			w.trees.Made(tree)
			path := tree.GetPath()
			var said tea.Cmd
			if err := w.kit.Move(path); err != nil {
				said = w.hub.Fail("This session now works in the worktree " + filepath.Base(path) + ", but this terminal could not move into it. " +
					strs.Full(err.Error()))
			} else {
				said = w.hub.Done("This session now works in the worktree " + filepath.Base(path) + ".")
			}
			return tea.Batch(w.page("Add a worktree", lines), said, w.load(nil, nil))
		}
	})
}

// Makes an archived worktree again, then reads the worktrees again
func (w *worktree) restore(archive *worktreesv1.Archive) tea.Cmd {
	w.busy("Restoring " + archive.GetName() + "...")
	request := &worktreesv1.RestoreRequest{Directory: w.cwd, Name: archive.GetName()}
	return tui.Call(w.hub, func() (*worktreesv1.RestoreResponse, error) {
		return w.service.Restore(w.kit.Env.Ctx, request)
	}, func(restored *worktreesv1.RestoreResponse) tea.Cmd {
		if failure := restored.GetError(); failure != "" {
			return tea.Batch(w.hub.Fail("Could not restore "+archive.GetName()+". "+strs.Full(failure)), w.load(nil, nil))
		}
		said := "Restored " + archive.GetName() + " to " + restored.GetPath()
		if branch := restored.GetBranch(); branch != "" && !restored.GetDetached() {
			said += ", on the branch " + branch
		}
		said += "."
		if n := len(restored.GetSkipped()); n > 0 {
			said += " " + strs.Count(n, "large untracked file") + " could not come back."
		}
		return tea.Batch(w.hub.Done(said), w.load(nil, nil))
	})
}

// prune deletes the worktrees and merged branches in the session repository that have no work, and always keeps the worktree where the
// terminal works. A dry run lists what a prune would delete. A page shows what happened
func (w *worktree) prune(dryRun bool) tea.Cmd {
	request := &worktreesv1.PruneRequest{Directory: w.cwd, DryRun: dryRun, Profile: w.profile}
	if active := w.trees.Active(); active != nil {
		request.Keep = active.GetPath()
	}
	if dryRun {
		w.busy("Working out what a prune would delete...")
	} else {
		w.busy("Pruning...")
	}
	return tui.Async(func() func() tea.Cmd {
		pruned, err := w.service.Prune(w.kit.Env.Ctx, request)
		return func() tea.Cmd {
			if connect.CodeOf(err) == connect.CodeFailedPrecondition {
				return w.hub.Fail("This folder is not inside a git repository, so it has no worktrees.")
			}
			if err != nil {
				return w.hub.Fail("Could not prune. " + strs.Full(lang.Reason(err)))
			}
			w.hub.Quiet()
			actions := pruned.GetActions()
			n := len(actions)
			var count []string
			switch {
			case n > 0 && dryRun:
				count = []string{strs.Count(n, "change") + " would be made."}
			case n > 0:
				count = []string{strs.Count(n, "change") + " made."}
			default:
				count = []string{"Nothing to delete: every remaining worktree and branch has work."}
			}
			var kept []string
			for _, each := range pruned.GetPreserved() {
				kept = append(kept, each.GetName()+": "+each.GetReason())
			}
			lines := render.Blocks(actions, count, render.Section("Kept with work", kept, w.kit.Env.Theme))
			if dryRun && n > 0 {
				return tea.Batch(w.preview(lines), w.load(nil, nil))
			}
			title := "Prune"
			if dryRun {
				title = "Prune preview"
			}
			return tea.Batch(w.page(title, lines), w.load(nil, nil))
		}
	})
}
