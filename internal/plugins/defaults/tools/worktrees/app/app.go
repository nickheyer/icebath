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

// worktreeContext is the keymap context for the worktree list.
const worktreeContext = "worktree"

var worktreeKeys = []keys.Action{
	{ID: "worktree.restore", Context: worktreeContext, Label: "restore", Doc: "Restore the selected archived worktree", Default: []string{"enter"}},
	{ID: "worktree.preview", Context: worktreeContext, Label: "preview", Doc: "Preview what pruning would delete without making changes", Default: []string{"d"}},
	{ID: "worktree.prune", Context: worktreeContext, Label: "prune", Doc: "Delete clean worktrees and merged branches", Default: []string{"p"}},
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

// handlerOf returns the handler name for a /worktree subcommand alias. It reports false when the subcommand is unknown.
func handlerOf(sub string) (string, bool) {
	switch sub {
	case "", "status", "show":
		return "status", true
	case "prune", "gc", "clean":
		return "prune", true
	case "list", "ls":
		return "list", true
	case "new", "add", "create":
		return "new", true
	}
	return "", false
}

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

// worktree manages the worktree list view for the focused session repository.
type worktree struct {
	kit      *tui.Kit
	service  worktreesv1connect.WorktreeServiceClient
	sessions sessionsv1connect.SessionServiceClient
	trees    ActiveTrees
	session  string
	// profile is the focused session's profile name.
	profile string
	hub     *cards.Hub
	list    *cards.List
	// cwd caches the resolved session or terminal working folder.
	cwd   string
	audit *worktreesv1.AuditResponse
	// Whether cwd is inside a git repository.
	repo   bool
	loaded bool
	err    error
	rows   []entry
	// noted tracks active busy notifications so user-triggered refreshes only clear their own spinner.
	noted int
	// reads returns a view-scoped context canceled on blur; dropped records whether an in-flight load was canceled.
	reads   func() context.Context
	dropped bool
}

// entry represents a managed worktree, external worktree, or archive row.
type entry struct {
	tree     *worktreesv1.TreeRecord
	external *worktreesv1.ExternalTree
	archive  *worktreesv1.Archive
}

// split separates the leading subcommand from the remaining argument text.
func split(argument string) (string, string) {
	argument = strings.TrimSpace(argument)
	at := strings.IndexFunc(argument, unicode.IsSpace)
	if at < 0 {
		return strings.ToLower(argument), ""
	}
	return strings.ToLower(argument[:at]), strings.TrimSpace(argument[at:])
}

// dry reports whether rest specifies --dry-run or -n.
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

// run opens the worktree list and dispatches the requested subcommand.
func (w *worktree) run(argument string) tea.Cmd {
	sub, rest := split(argument)
	handler, known := handlerOf(sub)
	open := w.open()
	return w.load(open, func() tea.Cmd {
		switch {
		case !known:
			return w.hub.Fail("Unknown /worktree command: " + sub + ". Use /worktree new <name>, /worktree list, or /worktree prune --dry-run.")
		case !w.repo:
			// The list empty state already explains that cwd is not a git repository.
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

// back reloads worktrees on focus if a previous load was canceled on blur.
func (w *worktree) back() tea.Cmd {
	if !w.dropped {
		return nil
	}
	w.dropped = false
	return w.load(nil, nil)
}

// status formats the status bar with the repository and active worktree.
func (w *worktree) status() string {
	switch {
	case !w.loaded || w.err != nil:
		return ""
	case !w.repo:
		return "Not inside a git repository"
	}
	status := render.CleanLine(w.audit.GetRepo()) + " · active in "
	active := w.trees.Active()
	if active == nil {
		return status + "the repository"
	}
	status += render.CleanLine(filepath.Base(active.GetPath()))
	if branch := render.CleanLine(active.GetBranch()); branch != "" {
		status += " on " + branch
	}
	return status
}

// empty returns the placeholder text shown when the list has no rows.
func (w *worktree) empty() string {
	return tui.Waiting(w.loaded, w.err, "No worktrees yet.")
}

// busy displays a footer spinner with text until the operation completes.
func (w *worktree) busy(text string) {
	w.noted++
	w.hub.Busy(text)
}

// reread triggers a user-initiated refresh with a spinner unless one is already active.
func (w *worktree) reread() tea.Cmd {
	if w.hub.Waiting() {
		return w.load(nil, nil)
	}
	w.busy("Loading worktrees...")
	mine := w.noted
	return w.read(nil, nil, func() {
		if w.noted == mine && w.hub.Waiting() {
			w.hub.Quiet()
		}
	})
}

// here reports whether path matches the currently active worktree.
func here(active *worktreesv1.Tree, path string) bool {
	return active != nil && filepath.Clean(active.GetPath()) == filepath.Clean(path)
}

// cells formats the table columns for a worktree or archive row.
func (w *worktree) cells(e entry, active *worktreesv1.Tree) []string {
	t := w.kit.Env.Theme
	switch {
	case e.tree != nil:
		state := render.Good("Has changes", t)
		switch {
		case here(active, e.tree.GetPath()):
			state = render.Cool("Active session", t)
		case strings.HasPrefix(e.tree.GetVerdict(), "reap"):
			state = render.Dim("Can be pruned", t)
		}
		return []string{render.CleanLine(e.tree.GetName()), render.Dim(render.CleanLine(e.tree.GetBranch()), t), state}
	case e.external != nil:
		state := ""
		switch {
		case here(active, e.external.GetPath()):
			state = render.Cool("Active session", t)
		case e.external.GetMissing():
			state = render.Warm("Missing folder", t)
		case e.external.GetLocked():
			state = render.Dim("Locked", t)
		}
		return []string{render.CleanLine(e.external.GetPath()), render.Dim(render.CleanLine(e.external.GetBranch()), t), state}
	}
	return []string{render.CleanLine(e.archive.GetName()), render.Dim(render.CleanLine(e.archive.GetBranch()), t), render.Dim("Archived "+strs.When(e.archive.GetCreated().AsTime()), t)}
}

// detail returns detail lines for the selected worktree or archive row.
func (w *worktree) detail(e entry) []string {
	t := w.kit.Env.Theme
	switch {
	case e.tree != nil:
		lines := []string{render.CleanLine(e.tree.GetPath())}
		facts := []string{strs.Rounded(time.Duration(e.tree.GetAgeDays()*float64(24*time.Hour))) + " old"}
		if e.tree.SizeMb != nil {
			facts = append(facts, strs.Size(float64(e.tree.GetSizeMb())*1024*1024))
		}
		if n := len(e.tree.GetUntracked()); n > 0 {
			facts = append(facts, strs.Count(n, "untracked file"))
		}
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
		if reason := render.CleanLine(e.tree.GetReason()); reason != "" {
			lines = append(lines, strs.Full(reason))
		}
		return lines
	case e.external != nil && e.external.GetMissing():
		return []string{render.CleanLine(e.external.GetPath()), render.Warm("Folder is missing, though git still tracks it. Pruning removes the stale entry.", t)}
	case e.external != nil:
		return []string{render.CleanLine(e.external.GetPath()), "Registered outside .worktrees; pruning will not touch it."}
	}
	lines := []string{"Archived worktree " + render.CleanLine(e.archive.GetName()) + ". Restore to recreate it."}
	if reason := render.CleanLine(e.archive.GetReason()); reason != "" {
		lines = append(lines, strs.Full("Archived because "+reason))
	}
	if path := render.CleanLine(e.archive.GetPath()); path != "" {
		lines = append(lines, render.Dim("Was in "+path, t))
	}
	if n := len(e.archive.GetSkipped()); n > 0 {
		lines = append(lines, render.Warm(strs.Count(n, "large untracked file")+" exceeded the archive limit and will not be restored.", t))
	}
	return lines
}

// load resolves the repository folder, refreshes worktree data, and runs then.
func (w *worktree) load(first tea.Cmd, then func() tea.Cmd) tea.Cmd { return w.read(first, then, nil) }

// read runs Status and Audit asynchronously, discards canceled results, updates rows, and invokes settled and then.
func (w *worktree) read(first tea.Cmd, then func() tea.Cmd, settled func()) tea.Cmd {
	cwd, window := w.cwd, w.kit.Env.WorkDir()
	// Scope reads to the list's visibility lifecycle once mounted.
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
			// If the view blurred mid-load, mark dropped so OnFocus triggers a reload.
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

// folder resolves the session's working directory or falls back to window.
func (w *worktree) folder(window string) string {
	if w.session != "" {
		// Use Resolve instead of Get to avoid loading the full message history.
		if got, err := w.sessions.Resolve(w.kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: w.session, Profile: w.profile}); err == nil &&
			got.GetSession().GetDirectory() != "" {
			return got.GetSession().GetDirectory()
		}
	}
	return window
}

// Confirmation prompt before pruning worktrees and branches.
var prunes = cards.Question{Text: "Delete clean worktrees and merged branches? Worktrees with unsaved changes are kept.", Verb: "Prune",
	Deletes: true}

// cleanLines sanitizes raw external git output lines for terminal display.
func cleanLines(in []string) []string {
	var out []string
	for _, line := range in {
		out = append(out, strings.Split(render.Clean(line), "\n")...)
	}
	return out
}

// page pushes a text page onto the hub.
func (w *worktree) page(title string, lines []string) tea.Cmd {
	return w.hub.Push(cards.NewPage(w.kit.Env, cards.PageSpec{Title: render.CleanLine(title), Key: "worktree:" + w.session + ":" + title,
		Lines: func(int) []string { return lines }}))
}

// preview pushes a dry-run prune preview page with a bound prune confirmation action.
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

// listed fetches and displays the raw git worktree list.
func (w *worktree) listed() tea.Cmd {
	if !w.repo {
		return nil
	}
	w.busy("Loading git worktree list...")
	cwd := w.cwd
	return tui.Call(w.hub, func() (*worktreesv1.ListResponse, error) {
		return w.service.List(w.kit.Env.Ctx, &worktreesv1.ListRequest{Directory: cwd})
	}, func(listed *worktreesv1.ListResponse) tea.Cmd {
		if len(listed.GetLines()) == 0 {
			return w.hub.Say("git did not list any worktrees.", cards.NoteInfo)
		}
		w.hub.Quiet()
		return w.page("As git lists them", cleanLines(listed.GetLines()))
	})
}

// ask prompts for a new worktree name (auto-generated if blank).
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

// create creates a worktree, moves the session and terminal into it, or cleans it up on failure.
func (w *worktree) create(name string) tea.Cmd {
	w.busy("Creating worktree...")
	cwd := w.cwd
	return tui.Async(func() func() tea.Cmd {
		ctx := w.kit.Env.Ctx
		created, err := w.service.Create(ctx, &worktreesv1.CreateRequest{Directory: cwd, Name: name, Pid: int64(os.Getpid()), Profile: w.profile})
		if err != nil {
			return func() tea.Cmd { return w.hub.Fail("Could not create worktree. " + strs.Full(lang.Reason(err))) }
		}
		if created.GetRepo() == "" {
			return func() tea.Cmd { return w.hub.Fail("Open a Git repository before creating a worktree.") }
		}
		lines := created.GetLines()
		tree := created.GetTree()
		if tree == nil {
			return func() tea.Cmd {
				w.hub.Quiet()
				return w.page("Add a worktree", cleanLines(lines))
			}
		}
		entered, err := w.service.Enter(ctx, &worktreesv1.EnterRequest{SessionId: w.session, Tree: tree, Profile: w.profile})
		if err != nil {
			// Show the failure toast and display git and cleanup output on the page.
			said := "Created the worktree, but could not move this session into it. " + strs.Full(lang.Reason(err))
			// Select any leftover worktree in the list so the user can prune it.
			kept := true
			if settled, err := w.service.Settle(ctx, &worktreesv1.SettleRequest{Tree: tree, Pid: int64(os.Getpid()), Profile: w.profile}); err == nil {
				lines = append(lines, settled.GetLines()...)
				kept = !settled.GetGone()
			} else {
				said += " Cleanup failed. " + strs.Full(lang.Reason(err))
			}
			return func() tea.Cmd {
				w.hub.Quiet()
				return tea.Batch(w.page("Add a worktree", cleanLines(lines)), w.hub.Fail(said), w.load(nil, func() tea.Cmd {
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
				said = w.hub.Fail("Session moved to worktree " + filepath.Base(path) + ", but the terminal could not change directory. " +
					strs.Full(err.Error()))
			} else {
				said = w.hub.Done("Session moved to worktree " + filepath.Base(path) + ".")
			}
			return tea.Batch(w.page("Add a worktree", cleanLines(lines)), said, w.load(nil, nil))
		}
	})
}

// restore recreates an archived worktree and refreshes the list.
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
			said += " on branch " + branch
		}
		said += "."
		if n := len(restored.GetSkipped()); n > 0 {
			said += " " + strs.Count(n, "large untracked file") + " could not be restored."
		}
		return tea.Batch(w.hub.Done(said), w.load(nil, nil))
	})
}

// prune deletes clean worktrees and merged branches while preserving the active terminal worktree.
func (w *worktree) prune(dryRun bool) tea.Cmd {
	request := &worktreesv1.PruneRequest{Directory: w.cwd, DryRun: dryRun, Profile: w.profile}
	if active := w.trees.Active(); active != nil {
		request.Keep = active.GetPath()
	}
	if dryRun {
		w.busy("Calculating prune preview...")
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
			actions := cleanLines(pruned.GetActions())
			n := len(pruned.GetActions())
			var count []string
			switch {
			case n > 0 && dryRun:
				count = []string{strs.Count(n, "change") + " planned."}
			case n > 0:
				count = []string{strs.Count(n, "change") + " completed."}
			default:
				count = []string{"Nothing to delete: all remaining worktrees and branches have active work."}
			}
			var kept []string
			for _, each := range pruned.GetPreserved() {
				kept = append(kept, render.CleanLine(each.GetName())+": "+render.CleanLine(each.GetReason()))
			}
			lines := render.Blocks(actions, count, render.Section("Preserved", kept, w.kit.Env.Theme))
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
