package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	checkpointsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/checkpoints/v1/checkpointsv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for session checkpoints and checkpoint storage.
const (
	rollbackContext = "checkpoints.rollback"
	storageContext  = "checkpoints.storage"
)

var rollbackKeys = []keys.Action{
	{ID: "checkpoints.restore", Context: rollbackContext, Label: "restore", Doc: "Restore the agent's changes since the checkpoint, keeping your edits", Default: []string{"enter"}},
	{ID: "checkpoints.restore.all", Context: rollbackContext, Label: "restore all", Doc: "Restore every file changed since the checkpoint, including your edits", Default: []string{"a"}},
	{ID: "checkpoints.diff", Context: rollbackContext, Label: "changes", Doc: "Show changes since the checkpoint", Default: []string{"d"}},
	{ID: "checkpoints.file", Context: rollbackContext, Label: "file", Doc: "Restore a single file from the checkpoint", Default: []string{"f"}},
	{ID: "checkpoints.session", Context: rollbackContext, Label: "overall", Doc: "Show all changes since the oldest checkpoint", Default: []string{"s"}},
}

var storageKeys = []keys.Action{
	{ID: "checkpoints.prune", Context: storageContext, Label: "prune", Doc: "Delete old checkpoints and checkpoints for deleted projects", Default: []string{"p"}},
	{ID: "checkpoints.clear.legacy", Context: storageContext, Label: "clear archives", Doc: "Delete archives left from the old checkpoint directory", Default: []string{"l"}},
	{ID: "checkpoints.clear", Context: storageContext, Label: "clear", Doc: "Delete every checkpoint", Default: []string{"x"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	c := &clients{checkpoints: checkpointsv1connect.NewCheckpointServiceClient(conn), sessions: sessionsv1connect.NewSessionServiceClient(conn),
		agents: agentv1connect.NewAgentServiceClient(conn), tools: toolsv1connect.NewToolServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn)}
	return []tui.Screen{
		{
			ID:      "rollback",
			Group:   tui.GroupAbilities,
			Order:   30,
			Title:   "Rollback",
			Short:   "Restore files from a checkpoint",
			Slash:   []string{"rollback"},
			Usage:   "[list|diff [N]|<N> [file] [--all]]",
			Actions: rollbackKeys,
			Where:   map[string]string{rollbackContext: "session checkpoints"},
			Open:    c.rollback,
		},
		{
			ID:      "checkpoints",
			Group:   tui.GroupAbilities,
			Order:   120,
			Title:   "Checkpoints",
			Short:   "Free checkpoint storage",
			Slash:   []string{"checkpoints"},
			Usage:   "[@profile]",
			Actions: storageKeys,
			Where:   map[string]string{storageContext: "checkpoint storage"},
			Open:    c.storage,
		},
	}
}

type clients struct {
	checkpoints checkpointsv1connect.CheckpointServiceClient
	sessions    sessionsv1connect.SessionServiceClient
	agents      agentv1connect.AgentServiceClient
	tools       toolsv1connect.ToolServiceClient
	settings    configv1connect.ConfigServiceClient
}

// Displayed when /rollback runs with checkpoints disabled.
const turnOn = "Checkpoints are disabled, so none were saved. Enable Save in Checkpoints to snapshot files before the agent edits them."

// rollback opens the checkpoint list, diff view, or restore flow for the focused session.
func (c *clients) rollback(kit *tui.Kit, argument string) tea.Cmd {
	shown, chat := kit.Focused().(tui.Sessioned)
	if !chat {
		return wm.Notify("Focus a session first. Rollback restores the focused session's files.", wm.Info)
	}
	session := shown.Session()
	// Fresh sessions without any sent messages do not have checkpoints yet.
	if session == "" {
		return wm.Notify("This session does not have checkpoints yet. Send a message first.", wm.Info)
	}
	r := &rollback{clients: c, kit: kit, session: session, profile: shown.Profile(), titles: map[string]string{}}
	words := strings.Fields(argument)
	first := ""
	if len(words) > 0 {
		first = strings.ToLower(words[0])
	}
	switch first {
	case "", "list", "ls":
		return r.open(nil)
	case "diff":
		reference := ""
		if len(words) > 1 {
			reference = words[1]
		}
		return r.diff(nil, reference)
	}
	var files []string
	all := false
	for _, word := range words[1:] {
		if lower := strings.ToLower(word); lower == "--all" || lower == "--force" {
			all = true
			continue
		}
		files = append(files, word)
	}
	// Single-file restores run directly; full-project restores confirm first.
	if len(files) > 0 {
		return r.restore(nil, words[0], strings.Join(files, " "), all)
	}
	return r.open(func() tea.Cmd { return r.ask(words[0], all) })
}

// rollback manages the /rollback overlay state for a single session.
type rollback struct {
	*clients
	kit     *tui.Kit
	session string
	// Session profile included in all checkpoint requests.
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.ListResponse
	// Tool titles indexed by tool name for checkpoint reason labels.
	titles map[string]string
	loaded bool
	err    error
	// Active busy-note counter so user-triggered refreshes clear only their own spinner.
	noted int
	// Context tied to overlay visibility; dropped tracks aborted reads to retry on refocus.
	reads   func() context.Context
	dropped bool
}

// off opens checkpoint settings for the profile and explains how to enable checkpoints.
func (r *rollback) off(name string) tea.Cmd {
	return tea.Batch(r.kit.Open(configapp.Settings, profile.Join(name, checkpointsconfig.Key)), wm.Notify(turnOn, wm.Info))
}

// busy increments the active note counter and displays a spinner message.
func (r *rollback) busy(hub *cards.Hub, text string) {
	r.noted++
	hub.Busy(text)
}

// waiting opens a temporary spinner overlay for direct slash subcommands.
func (r *rollback) waiting(key, title, doing string) (*cards.Hub, tea.Cmd) {
	since := time.Now()
	hub := r.kit.Hub(key, cards.NewPage(r.kit.Env, cards.PageSpec{
		Title: title,
		Key:   key,
		Lines: func(int) []string { return []string{cards.Spinning(doing, since, r.kit.Env.Theme)} },
		Frame: func() (int, bool) { return cards.SpinFrame(since), true },
	}))
	return hub, r.kit.WM.ShowOverlay(hub)
}

// refused checks whether checkpoints are enabled for direct commands, returning a UI command on error or disabled state.
func (r *rollback) refused(hub *cards.Hub) func() tea.Cmd {
	response, err := r.checkpoints.List(r.kit.Env.Ctx, &checkpointsv1.ListRequest{SessionId: r.session, Profile: r.profile})
	switch {
	case err != nil:
		return func() tea.Cmd {
			return r.ended(hub, true, "Could not read the checkpoints. "+strs.Full(lang.Reason(err)), wm.Error)
		}
	case !response.GetEnabled():
		return func() tea.Cmd { return tea.Batch(r.kit.WM.DismissCard(hub), r.off(response.GetProfile())) }
	}
	return nil
}

// ended reports an error or status note in the list hub or dismisses the waiting dialog with a toast.
func (r *rollback) ended(hub *cards.Hub, command bool, text string, level wm.Level) tea.Cmd {
	switch {
	case command:
		return tea.Batch(r.kit.WM.DismissCard(hub), wm.Notify(text, level))
	case level == wm.Error:
		return hub.Fail(text)
	}
	return hub.Say(text, cards.NoteInfo)
}

// open shows the rollback list overlay and triggers an initial load.
func (r *rollback) open(then func() tea.Cmd) tea.Cmd {
	t := r.kit.Env.Theme
	r.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Rollback",
		Glyph:   t.Glyphs.Jobs,
		Key:     "checkpoints:rollback",
		Context: rollbackContext,
		Primary: "checkpoints.restore",
		Free:    map[string]bool{"checkpoints.session": true, "hub.refresh": true},
		// Show the checkpointed project directory in the status line.
		Status: func() string {
			if dir := render.CleanLine(r.state.GetDirectory()); dir != "" {
				return "For " + dir
			}
			return ""
		},
		Columns: []render.Column{{Right: true}, {}, {Flex: 1}, {}},
		Rows: func() [][]string {
			cur := r.kit.Env.Theme
			rows := make([][]string, len(r.state.GetCheckpoints()))
			for i, entry := range r.state.GetCheckpoints() {
				rows[i] = []string{strconv.Itoa(i + 1), strs.When(entry.GetWhen().AsTime()), r.reason(entry.GetReason()), render.Dim(changed(entry), cur)}
			}
			return rows
		},
		Facts: func(i int) []render.Fact { return r.facts(i) },
		// Show a spinner while loading; disabled checkpoints redirect to settings.
		Empty: func() string { return tui.Waiting(r.loaded, r.err, "No checkpoints yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "checkpoints.restore"}, {Action: "checkpoints.diff"}, {Action: "checkpoints.file"}, {Action: "checkpoints.restore.all"},
				{Action: "checkpoints.session"}}
		},
		OnFocus: func(*cards.List) tea.Cmd { return r.back() },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"checkpoints.restore":     func(_ *cards.List, i int) tea.Cmd { return r.ask(strconv.Itoa(i+1), false) },
			"checkpoints.restore.all": func(_ *cards.List, i int) tea.Cmd { return r.ask(strconv.Itoa(i+1), true) },
			"checkpoints.diff":        func(_ *cards.List, i int) tea.Cmd { return r.diff(r.hub, strconv.Itoa(i+1)) },
			"checkpoints.session":     func(*cards.List, int) tea.Cmd { return r.diff(r.hub, "") },
			"checkpoints.file": func(_ *cards.List, i int) tea.Cmd {
				number := strconv.Itoa(i + 1)
				return r.kit.Ask(r.hub, "Restore one file from checkpoint "+number, cards.Field{Label: "File",
					Help: "The file's path inside " + r.state.GetDirectory() + "."}, "Restore",
					func(file string) tea.Cmd { return r.restore(r.hub, number, file, false) })
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return r.reread() },
		},
	})
	r.list.ToggleDetail()
	r.hub = r.kit.Hub("checkpoints:rollback", r.list)
	r.reads = r.kit.While(r.hub)
	return tea.Batch(r.kit.WM.ShowOverlay(r.hub), r.load(then))
}

// back reloads checkpoints when the overlay regains focus after a canceled read.
func (r *rollback) back() tea.Cmd {
	if !r.dropped {
		return nil
	}
	r.dropped = false
	return r.load(nil)
}

// reread reloads checkpoints on user request with a footer spinner.
func (r *rollback) reread() tea.Cmd {
	if r.hub.Waiting() {
		return r.load(nil)
	}
	r.busy(r.hub, "Reading checkpoints...")
	mine := r.noted
	return r.read(nil, func() {
		if r.noted == mine && r.hub.Waiting() {
			r.hub.Quiet()
		}
	})
}

// ask selects the referenced checkpoint and prompts for confirmation before restoring.
func (r *rollback) ask(reference string, all bool) tea.Cmd {
	i := r.index(reference)
	if i < 0 {
		return r.hub.Fail("Checkpoint " + reference + " was not found for " + r.state.GetDirectory() + ".")
	}
	r.list.Select(i)
	number := strconv.Itoa(i + 1)
	q := cards.Question{Text: "Restore checkpoint " + number + "? This reverts the agent's changes and your last message while keeping your own edits.",
		Verb: "Restore"}
	if all {
		q = everything(number)
	}
	r.list.Confirm(q, func() tea.Cmd { return r.restore(r.hub, number, "", all) })
	return nil
}

// index resolves a 1-based list number or hash prefix to a checkpoint index, or -1 if not found.
func (r *rollback) index(reference string) int {
	entries := r.state.GetCheckpoints()
	if n, err := strconv.Atoi(reference); err == nil {
		if n >= 1 && n <= len(entries) {
			return n - 1
		}
		return -1
	}
	for i, entry := range entries {
		if reference != "" && strings.HasPrefix(entry.GetHash(), strings.ToLower(reference)) {
			return i
		}
	}
	return -1
}

// everything builds the confirmation prompt for restoring all changes including user edits.
func everything(number string) cards.Question {
	return cards.Question{Text: "Restore checkpoint " + number + " including your own edits? This reverts all changes and your last message.",
		Verb: "Restore all"}
}

// changed formats the modified file count for a checkpoint row.
func changed(entry *checkpointsv1.Checkpoint) string {
	if entry.GetFiles() == 0 {
		return ""
	}
	return strs.Count(int(entry.GetFiles()), "file")
}

// reason formats a human-readable label explaining why a checkpoint was created.
func (r *rollback) reason(text string) string {
	text = render.CleanLine(text)
	switch {
	case text == "":
		return "No reason saved"
	case strings.HasPrefix(text, "before terminal: "):
		return "Before command: " + strings.TrimPrefix(text, "before terminal: ")
	case strings.HasPrefix(text, "pre-rollback"):
		if _, to, ok := strings.Cut(text, "restoring to "); ok {
			return "Before rollback to " + strings.TrimSuffix(to, ")")
		}
		return "Before rollback"
	case strings.HasPrefix(text, "before "):
		name := strings.TrimPrefix(text, "before ")
		return "Before " + cmp.Or(r.titles[name], name)
	}
	return strs.Capital(text)
}

// facts returns metadata rows for the selected checkpoint.
func (r *rollback) facts(i int) []render.Fact {
	entries := r.state.GetCheckpoints()
	if i < 0 || i >= len(entries) {
		return nil
	}
	entry, changes := entries[i], ""
	if files := entry.GetFiles(); files > 0 {
		changes = fmt.Sprintf("%s, %s added, %s removed", strs.Count(int(files), "file"), strs.Count(int(entry.GetInsertions()), "line"),
			strs.Count(int(entry.GetDeletions()), "line"))
	}
	return []render.Fact{{Label: "Saved", Value: entry.GetWhen().AsTime().Local().Format("Jan 2 2006 at 15:04")}, {Label: "Changed", Value: changes},
		{Label: "Command", Value: "/rollback " + strconv.Itoa(i+1)}, {Label: "Folder", Value: render.CleanLine(r.state.GetDirectory())}, {Label: "Hash", Value: render.CleanLine(entry.GetHash())}}
}

// load fetches checkpoints and tool titles, opening settings if checkpoints are disabled.
func (r *rollback) load(then func() tea.Cmd) tea.Cmd { return r.read(then, nil) }

// read fetches checkpoints and tool titles asynchronously, invoking settled on completion.
func (r *rollback) read(then func() tea.Cmd, settled func()) tea.Cmd {
	// Tie list refreshes to overlay visibility; initial loads use the app context.
	ctx := r.kit.Env.Ctx
	if r.reads != nil {
		ctx = r.reads()
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := r.checkpoints.List(ctx, &checkpointsv1.ListRequest{SessionId: r.session, Profile: r.profile})
		var titles map[string]string
		if listed, err := r.tools.List(ctx, &toolsv1.ListRequest{Profile: r.profile}); err == nil {
			titles = make(map[string]string, len(listed.GetTools()))
			for _, tool := range listed.GetTools() {
				titles[tool.GetName()] = tool.GetTitle()
			}
		}
		return func() tea.Cmd {
			// Discard stale results if the overlay closed mid-read and mark for reload on return.
			if ctx.Err() != nil {
				r.dropped = true
				if settled != nil {
					settled()
				}
				return nil
			}
			if err == nil {
				r.state = response
			}
			if titles != nil {
				r.titles = titles
			}
			told := err != nil && (r.err == nil || settled != nil)
			r.err, r.loaded = err, true
			r.list.Refresh()
			if settled != nil {
				settled()
			}
			switch {
			case told:
				return r.hub.Fail(lang.Reason(err))
			case err == nil && !response.GetEnabled():
				return r.off(response.GetProfile())
			case err == nil && then != nil:
				return then()
			}
			return nil
		}
	})
}

// diff displays changes since the given checkpoint or since the oldest checkpoint.
func (r *rollback) diff(hub *cards.Hub, checkpoint string) tea.Cmd {
	since := "checkpoint " + checkpoint
	if checkpoint == "" {
		since = "the oldest checkpoint"
	}
	title, doing := "Changes since "+since, "Reading the changes since "+since
	command := hub == nil
	var opened tea.Cmd
	if command {
		hub, opened = r.waiting("checkpoints:diff", title, doing)
	} else {
		r.busy(hub, doing+"...")
	}
	return tea.Batch(opened, tui.Async(func() func() tea.Cmd {
		if command {
			if refused := r.refused(hub); refused != nil {
				return refused
			}
		}
		response, err := r.checkpoints.Diff(r.kit.Env.Ctx, &checkpointsv1.DiffRequest{SessionId: r.session, Checkpoint: checkpoint, Profile: r.profile})
		var delta *changes
		if err == nil {
			delta = split(response)
		}
		return func() tea.Cmd {
			switch {
			case err != nil:
				return r.ended(hub, command, "Could not show the changes since "+since+". "+strs.Full(lang.Reason(err)), wm.Error)
			case response.GetHash() == "":
				return r.ended(hub, command, "No checkpoints exist for this folder yet.", wm.Info)
			case strings.TrimSpace(response.GetStat()) == "" && strings.TrimSpace(response.GetDiff()) == "":
				return r.ended(hub, command, "Nothing changed since "+since+".", wm.Info)
			}
			delta.env, delta.since = r.kit.Env, time.Now()
			delta.page = cards.NewPage(r.kit.Env, cards.PageSpec{
				Title:  title,
				Key:    "checkpoints:diff:" + response.GetHash(),
				Fitted: true,
				Lines:  delta.lines,
				Frame:  delta.frame,
			})
			if command {
				// Do not reopen if the user dismissed the waiting dialog.
				if !hub.Shown() {
					return nil
				}
				return hub.Swap(delta.page)
			}
			hub.Quiet()
			return hub.Push(delta.page)
		}
	}))
}

// changes stores parsed diff lines and caches width-wrapped, syntax-colored output off the UI loop.
type changes struct {
	env   *cards.Env
	page  *cards.Page
	since time.Time
	stat  []string
	patch []string
	kinds []diff.Kind
	// Cached painted output and render parameters.
	shown   []string
	painted bool
	at      paintAt
	asked   paintAt
	running bool
}

// paintAt identifies a render width and theme ID.
type paintAt struct {
	w    int
	look theme.ID
}

// split parses a DiffResponse into summary lines, patch lines, and diff kinds.
func split(response *checkpointsv1.DiffResponse) *changes {
	c := &changes{}
	for _, line := range strings.Split(render.Clean(response.GetStat()), "\n") {
		if line != "" {
			c.stat = append(c.stat, line)
		}
	}
	c.patch = strings.Split(render.Clean(response.GetDiff()), "\n")
	c.kinds = diff.Kinds(c.patch)
	return c
}

// lines returns cached painted lines for w, starting an async repaint if the width or theme changed.
func (c *changes) lines(w int) []string {
	at := paintAt{w: w, look: c.env.Theme.ID()}
	if c.painted && c.at == at {
		return c.shown
	}
	if !c.running || c.asked != at {
		c.start(at)
	}
	if c.painted {
		return c.shown
	}
	return []string{cards.Spinning("Drawing the changes", c.since, c.env.Theme)}
}

// frame drives the loading spinner until the first paint completes.
func (c *changes) frame() (int, bool) {
	if c.painted {
		return -1, false
	}
	return cards.SpinFrame(c.since), true
}

// start repaints diff lines asynchronously, coalescing concurrent width/theme updates.
func (c *changes) start(at paintAt) {
	c.asked = at
	if c.running {
		return
	}
	c.running = true
	t := c.env.Theme
	at.look = t.ID()
	go func() {
		shown := c.draw(at.w, t)
		c.env.Send(cards.PageChange{Page: c.page, Change: func() tea.Cmd {
			c.running = false
			c.shown, c.at, c.painted = shown, at, true
			if c.asked != at {
				c.start(c.asked)
			}
			return nil
		}})
	}()
}

// draw renders dimmed summary lines and colored diff lines wrapped to w.
func (c *changes) draw(w int, t theme.Theme) []string {
	var stat, patch []string
	for _, line := range c.stat {
		for _, part := range strings.Split(render.Wrap(line, w), "\n") {
			stat = append(stat, render.Dim(part, t))
		}
	}
	for i, line := range c.patch {
		for _, part := range strings.Split(render.Wrap(line, w), "\n") {
			patch = append(patch, paint(part, line, c.kinds[i], t))
		}
	}
	return render.Blocks(stat, patch)
}

// paint styles a single diff line according to its kind.
func paint(shown, line string, kind diff.Kind, t theme.Theme) string {
	switch kind {
	case diff.Header:
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "diff ") || strings.HasPrefix(line, "index ") {
			return render.Heading(shown, t)
		}
	case diff.Head:
		return render.Cool(shown, t)
	case diff.Added:
		return render.Good(shown, t)
	case diff.Removed:
		return render.Bad(shown, t)
	case diff.Note:
		return render.Dim(shown, t)
	}
	return shown
}

// restore reverts a project or single file to a checkpoint and rolls back the last message on full restores.
func (r *rollback) restore(hub *cards.Hub, checkpoint, file string, all bool) tea.Cmd {
	doing := "Restoring checkpoint " + checkpoint
	command := hub == nil
	var opened tea.Cmd
	if command {
		hub, opened = r.waiting("checkpoints:restored:"+r.session, doing, doing)
	} else {
		r.busy(hub, doing+"...")
	}
	return tea.Batch(opened, tui.Async(func() func() tea.Cmd {
		ctx := r.kit.Env.Ctx
		if command {
			if refused := r.refused(hub); refused != nil {
				return refused
			}
		}
		response, err := r.checkpoints.Restore(ctx, &checkpointsv1.RestoreRequest{SessionId: r.session, Checkpoint: checkpoint, File: file, All: all,
			Profile: r.profile})
		took := ""
		// Only roll back the last chat turn after a full-project restore that actually changed files.
		if err == nil && file == "" && response.GetSafety() != "" {
			took = r.takeBack()
		}
		return func() tea.Cmd {
			if err != nil {
				return r.ended(hub, command, "Could not restore checkpoint "+checkpoint+". "+strs.Full(lang.Reason(err)), wm.Error)
			}
			// Show the restore summary and message-rollback result in a toast, and list details on the report page.
			done := wm.Notify(strings.TrimSpace(summary(response, checkpoint)+" "+took), wm.Info)
			kept := file == "" && response.GetSafe() && len(response.GetKeptEdits()) > 0
			owner := hub
			title := "Restored checkpoint " + checkpoint
			if response.GetSafety() == "" {
				title = "Nothing restored from checkpoint " + checkpoint
			}
			page := cards.NewPage(r.kit.Env, cards.PageSpec{
				Title:   title,
				Key:     "checkpoints:restored:" + r.session,
				Context: rollbackContext,
				Lines:   func(int) []string { return r.report(response, checkpoint) },
				Hints: func(*cards.Page) []wm.Hint {
					if kept {
						return []wm.Hint{{Action: "checkpoints.restore.all"}}
					}
					return nil
				},
				Actions: map[string]func(*cards.Page) tea.Cmd{
					"checkpoints.restore.all": func(p *cards.Page) tea.Cmd {
						if kept {
							p.Confirm(everything(checkpoint), func() tea.Cmd { return tea.Batch(owner.Close(p), r.restore(owner, checkpoint, "", true)) })
						}
						return nil
					},
				},
			})
			switch {
			case command && hub.Shown():
				return tea.Batch(hub.Swap(page), done)
			case command:
				// Open a new results hub if the user dismissed the waiting dialog mid-restore.
				owner = r.kit.Hub(page.Key(), page)
				return tea.Batch(r.kit.WM.ShowOverlay(owner), done)
			}
			hub.Quiet()
			// Direct commands have no list to refresh.
			if r.list != nil {
				return tea.Batch(hub.Push(page), r.load(nil), done)
			}
			return tea.Batch(hub.Push(page), done)
		}
	}))
}

// summary builds the toast message summarizing a restore outcome or why nothing changed.
func summary(restored *checkpointsv1.RestoreResponse, checkpoint string) string {
	if restored.GetSafety() != "" {
		if deleted := len(restored.GetDeleted()); deleted > 0 {
			return "Restored checkpoint " + checkpoint + " and removed " + strs.Count(deleted, "file") + " not in that checkpoint."
		}
		return "Restored checkpoint " + checkpoint + "."
	}
	edits, oversize, failed, linked := len(restored.GetKeptEdits()), len(restored.GetKeptOversize()), len(restored.GetFailedDeletes()),
		len(restored.GetLinked())
	switch {
	case edits > 0 && oversize == 0 && failed == 0 && linked == 0:
		return "Nothing was restored from checkpoint " + checkpoint + " because you edited every file changed after it was saved."
	case edits > 0 || oversize > 0 || failed > 0 || linked > 0:
		return "Nothing was restored from checkpoint " + checkpoint + ", so no file changed."
	}
	return "Nothing was restored because your files already match checkpoint " + checkpoint + "."
}

// undoing returns the undo hint naming the pre-rollback safety checkpoint and rollback command (--all for whole-project restores so
// rollback writes are not skipped as user edits, or the explicit path for single-file/folder restores).
func undoing(restored *checkpointsv1.RestoreResponse) string {
	safety := render.CleanLine(restored.GetSafety())
	command := "/rollback " + safety + " --all"
	if file := render.CleanLine(restored.GetFile()); file != "" {
		command = "/rollback " + safety + " " + file
	}
	return "Checkpoint " + safety + " saved your files before this rollback. Run " + command + " to undo it."
}

// report formats the detail lines for the restore result page.
func (r *rollback) report(restored *checkpointsv1.RestoreResponse, checkpoint string) []string {
	t := r.kit.Env.Theme
	files := func(heading string, paths []string) []string {
		cleaned := make([]string, len(paths))
		for i, p := range paths {
			cleaned[i] = render.CleanLine(p)
		}
		return render.Section(heading, cleaned, t)
	}
	var kept []string
	if edits := restored.GetKeptEdits(); len(edits) > 0 {
		kept = append(files("Your edits, kept", edits), render.Dim("Use Restore all to revert these edits too.", t))
	}
	oversize := files("Skipped (no checkpoint could save them)", restored.GetKeptOversize())
	failed := files("Could not delete (files remain)", restored.GetFailedDeletes())
	linked := files("Skipped (blocked by a link, junction, or mount point)", restored.GetLinked())
	// When nothing changed, show the summary and only the skipped/kept sections.
	if restored.GetSafety() == "" {
		return render.Blocks([]string{summary(restored, checkpoint)}, kept, oversize, failed, linked)
	}
	var lines []string
	if file := render.CleanLine(restored.GetFile()); file != "" {
		lines = append(lines, "Only "+file+" was restored.")
	}
	if reason := strings.TrimSpace(restored.GetReason()); reason != "" {
		lines = append(lines, render.Dim("The checkpoint was saved "+strs.Lower(r.reason(reason))+".", t))
	}
	lines = append(lines, undoing(restored))
	// Safe restores include deleted paths in Restored, so split them into separate sections here.
	deleted := restored.GetDeleted()
	written := slices.DeleteFunc(slices.Clone(restored.GetRestored()), func(rel string) bool { return slices.Contains(deleted, rel) })
	return render.Blocks(lines, files("Restored", written), files("Removed (not in the checkpoint)", deleted), kept, oversize, failed, linked)
}

// takeBack removes the last user message and its reply after a full-project restore.
func (r *rollback) takeBack() string {
	ctx := r.kit.Env.Ctx
	got, err := r.sessions.Get(ctx, &sessionsv1.GetRequest{Id: r.session, Profile: r.profile})
	if err != nil {
		return "Your last message was kept. " + strs.Full(lang.Reason(err))
	}
	var last *sessionsv1.Message
	for _, message := range slices.Backward(got.GetMessages()) {
		if message.GetRole() == sessionsv1.Role_ROLE_USER && message.GetDisplay() != "hidden" && message.GetDisplay() != "auto_continue" {
			last = message
			break
		}
	}
	if last == nil {
		return ""
	}
	edited, err := r.agents.Edit(ctx, &agentv1.EditRequest{SessionId: r.session, MessageId: last.GetId(), Profile: r.profile})
	if err != nil {
		return "Your last message was kept. " + strs.Full(lang.Reason(err))
	}
	return "Removed your last message and its reply (" + strs.Count(int(edited.GetRemoved()), "message") +
		" total) so the agent forgets rolled-back changes."
}

// storage opens the checkpoint storage manager for a profile.
func (c *clients) storage(kit *tui.Kit, argument string) tea.Cmd {
	name, _ := profile.Split(argument)
	return (&storage{clients: c, kit: kit, profile: name}).open()
}

// storage manages the /checkpoints storage overlay for a profile.
type storage struct {
	*clients
	kit *tui.Kit
	// Target profile name, or the active profile when empty.
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.StatusResponse
	// Profile Checkpoints settings used as defaults for pruning, plus any load error.
	keep, limit *configv1.Setting
	missing     error
	// Resolved retention days and max size in MB.
	days, megabytes int
	// Projects sorted by most recent checkpoint first.
	projects []*checkpointsv1.Project
	loaded   bool
	err      error
	// Active busy-note counter for user-triggered refreshes.
	noted int
	// Context tied to overlay visibility; dropped tracks aborted reads to retry on refocus.
	reads   func() context.Context
	dropped bool
}

// sorted returns projects ordered newest-first by last checkpoint time.
func sorted(projects []*checkpointsv1.Project) []*checkpointsv1.Project {
	projects = slices.Clone(projects)
	slices.SortStableFunc(projects, func(a, b *checkpointsv1.Project) int { return b.GetTouched().AsTime().Compare(a.GetTouched().AsTime()) })
	return projects
}

// orphans returns projects with directories missing from disk.
func (s *storage) orphans() []*checkpointsv1.Project {
	return slices.DeleteFunc(slices.Clone(s.state.GetProjects()), func(project *checkpointsv1.Project) bool { return project.GetExists() })
}

// folder returns the project directory or a fallback label.
func folder(project *checkpointsv1.Project) string {
	return cmp.Or(project.GetWorkdir(), "Unknown folder")
}

func (s *storage) open() tea.Cmd {
	t := s.kit.Env.Theme
	title := "Checkpoints"
	if s.profile != "" {
		title += " · " + s.profile
	}
	var shown []*checkpointsv1.Project
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Jobs,
		Key:     "checkpoints:storage",
		Context: storageContext,
		Shared:  []string{cards.HubContext},
		Status:  s.status,
		Columns: []render.Column{{Flex: 1}, {}, {Rank: -1}, {}},
		Rows: func() [][]string {
			cur := s.kit.Env.Theme
			shown = s.projects
			rows := make([][]string, len(shown))
			for i, project := range shown {
				state := ""
				if !project.GetExists() {
					state = render.Warm("Missing folder", cur)
				}
				rows[i] = []string{render.CleanLine(folder(project)), strs.Count(int(project.GetCommits()), "checkpoint"), render.Dim(s.last(project), cur), state}
			}
			return rows
		},
		Detail: func(i int) []string { return s.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return s.facts(shown[i], !s.list.Shows(2)) },
		// Show a spinner while loading storage status.
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "No checkpoints yet.") },
		Free:  map[string]bool{"checkpoints.prune": true, "checkpoints.clear.legacy": true, "checkpoints.clear": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var out []wm.Hint
			if i >= 0 && i < len(shown) && !shown[i].GetExists() {
				out = append(out, wm.Hint{Action: "hub.remove", Label: "delete"})
			}
			if len(s.state.GetProjects()) > 0 {
				out = append(out, wm.Hint{Action: "checkpoints.prune"})
			}
			if len(s.state.GetArchives()) > 0 {
				out = append(out, wm.Hint{Action: "checkpoints.clear.legacy"})
			}
			if len(s.state.GetProjects()) > 0 || len(s.state.GetArchives()) > 0 {
				out = append(out, wm.Hint{Action: "checkpoints.clear"})
			}
			return out
		},
		OnFocus: func(*cards.List) tea.Cmd { return s.back() },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				project := shown[i]
				if project.GetExists() {
					return nil
				}
				l.Confirm(cards.Question{Text: "Delete " + strs.Count(int(project.GetCommits()), "checkpoint") + " for " + filepath.Base(folder(project)) +
					" (missing folder)? You cannot roll back to them afterward.", Verb: "Delete", Deletes: true}, func() tea.Cmd { return s.drop(project) })
				return nil
			},
			"checkpoints.prune": func(*cards.List, int) tea.Cmd {
				if len(s.state.GetProjects()) == 0 {
					return nil
				}
				return s.prune()
			},
			"checkpoints.clear.legacy": func(l *cards.List, _ int) tea.Cmd {
				archives := len(s.state.GetArchives())
				if archives == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Delete the " + strs.Count(archives, "old checkpoint archive") + "? That frees " +
					strs.Bytes(s.state.GetLegacyBytes()) + ", and their contents can't be recovered.", Verb: "Delete", Deletes: true}, s.clearLegacy)
				return nil
			},
			"checkpoints.clear": func(l *cards.List, _ int) tea.Cmd {
				if len(s.state.GetProjects()) == 0 && len(s.state.GetArchives()) == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Delete every checkpoint for every project? You can't roll back to any of them after this.", Verb: "Delete",
					Deletes: true}, s.clear)
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.reread() },
		},
	})
	s.list.ToggleDetail()
	s.hub = s.kit.Hub("checkpoints:storage", s.list)
	s.reads = s.kit.While(s.hub)
	return tea.Batch(s.kit.WM.ShowOverlay(s.hub), s.load())
}

// back reloads storage when the overlay regains focus after a canceled read.
func (s *storage) back() tea.Cmd {
	if !s.dropped {
		return nil
	}
	s.dropped = false
	return s.load()
}

// busy increments the active note counter and displays a spinner message.
func (s *storage) busy(text string) {
	s.noted++
	s.hub.Busy(text)
}

// reread reloads storage on user request with a footer spinner.
func (s *storage) reread() tea.Cmd {
	if s.hub.Waiting() {
		return s.load()
	}
	s.busy("Reading checkpoint storage...")
	mine := s.noted
	return s.read(func() {
		if s.noted == mine && s.hub.Waiting() {
			s.hub.Quiet()
		}
	})
}

// status formats the footer summary of disk usage and archive counts.
func (s *storage) status() string {
	if !s.loaded || s.err != nil || (len(s.state.GetProjects()) == 0 && len(s.state.GetArchives()) == 0) {
		return ""
	}
	status := strs.Bytes(s.state.GetTotalBytes()) + " in " + render.CleanLine(s.state.GetBase())
	if archives := len(s.state.GetArchives()); archives > 0 {
		status += " · " + strs.Bytes(s.state.GetLegacyBytes()) + " in " + strs.Count(archives, "old archive")
	}
	return status
}

// last formats the relative time of the project's newest checkpoint.
func (s *storage) last(project *checkpointsv1.Project) string {
	if project.GetTouched() == nil {
		return ""
	}
	return strs.When(project.GetTouched().AsTime())
}

// detail returns warning lines for projects with missing directories.
func (s *storage) detail(project *checkpointsv1.Project) []string {
	var lines []string
	if !project.GetExists() {
		lines = append(lines, render.Warm("The folder may have been deleted, or its drive, share, or VPN is disconnected.", s.kit.Env.Theme))
	}
	return lines
}

// facts returns metadata rows for a project.
func (s *storage) facts(project *checkpointsv1.Project, hidden bool) []render.Fact {
	last, first := "", ""
	if hidden {
		last = s.last(project)
	}
	if project.GetCreated() != nil {
		first = strs.When(project.GetCreated().AsTime())
	}
	return []render.Fact{{Label: "Last saved", Value: last}, {Label: "First saved", Value: first}}
}

// load fetches storage status and profile checkpoint settings.
func (s *storage) load() tea.Cmd { return s.read(nil) }

// read fetches storage status and checkpoint settings asynchronously, invoking settled on completion.
func (s *storage) read(settled func()) tea.Cmd {
	// Tie list refreshes to overlay visibility; initial loads use the app context.
	ctx := s.kit.Env.Ctx
	if s.reads != nil {
		ctx = s.reads()
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := s.checkpoints.Status(ctx, &checkpointsv1.StatusRequest{Profile: s.profile})
		var keep, limit *configv1.Setting
		var missing error
		var days, megabytes int
		var projects []*checkpointsv1.Project
		if err == nil {
			projects = sorted(response.GetProjects())
			keep, missing = s.option(ctx, response.GetProfile(), checkpointsconfig.Retention)
			if missing == nil {
				limit, missing = s.option(ctx, response.GetProfile(), checkpointsconfig.MaxTotalSize)
			}
			// Resolve ${VAR} placeholders for prune defaults and warning limits.
			if missing == nil {
				days, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.Retention, 24*time.Hour)
			}
			if missing == nil {
				megabytes, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.MaxTotalSize, 0)
			}
		}
		return func() tea.Cmd {
			// Discard stale results if the overlay closed mid-read and mark for reload on return.
			if ctx.Err() != nil {
				s.dropped = true
				if settled != nil {
					settled()
				}
				return nil
			}
			if err == nil {
				s.state, s.projects, s.keep, s.limit, s.missing, s.days, s.megabytes = response, projects, keep, limit, missing, days, megabytes
			}
			told := err != nil && (s.err == nil || settled != nil)
			s.err, s.loaded = err, true
			s.list.Refresh()
			if settled != nil {
				settled()
			}
			if told {
				return s.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// option fetches a profile setting by key.
func (s *storage) option(ctx context.Context, name, key string) (*configv1.Setting, error) {
	got, err := s.settings.Get(ctx, &configv1.GetRequest{Key: key, Profile: name})
	if err != nil {
		return nil, err
	}
	return got.GetSetting(), nil
}

// used resolves a profile setting to an integer value using unit.
func (s *storage) used(ctx context.Context, name, key string, unit time.Duration) (int, error) {
	value, err := app.Used(ctx, s.settings, key, name)
	if err != nil {
		return 0, err
	}
	n, _ := whole(value, unit)
	return n, nil
}

// failures formats an error count suffix for cleanup failures.
func failures(failed int32) string {
	if failed == 0 {
		return ""
	}
	return " " + strs.Number(float64(failed)) + " failed to delete; see the log for details."
}

// clearLegacy deletes legacy checkpoint archives.
func (s *storage) clearLegacy() tea.Cmd {
	s.busy("Deleting the old archives...")
	name := s.state.GetProfile()
	return tui.Call(s.hub, func() (*checkpointsv1.ClearLegacyResponse, error) {
		return s.checkpoints.ClearLegacy(s.kit.Env.Ctx, &checkpointsv1.ClearLegacyRequest{Profile: name})
	}, func(cleared *checkpointsv1.ClearLegacyResponse) tea.Cmd {
		text := "Deleted " + strs.Count(int(cleared.GetDeleted()), "old archive") + " and freed " + strs.Bytes(cleared.GetFreed()) + "."
		if cleared.GetErrors() > 0 {
			return tea.Batch(s.hub.Fail(text+failures(cleared.GetErrors())), s.load())
		}
		return tea.Batch(s.hub.Done(text), s.load())
	})
}

// clear deletes all checkpoints for the profile.
func (s *storage) clear() tea.Cmd {
	s.busy("Deleting every checkpoint...")
	name := s.state.GetProfile()
	return tui.Call(s.hub, func() (*checkpointsv1.ClearResponse, error) {
		return s.checkpoints.Clear(s.kit.Env.Ctx, &checkpointsv1.ClearRequest{Profile: name})
	}, func(cleared *checkpointsv1.ClearResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Deleted every checkpoint and freed "+strs.Bytes(cleared.GetFreed())+"."), s.load())
	})
}

// drop deletes checkpoints for a single project with a missing directory.
func (s *storage) drop(project *checkpointsv1.Project) tea.Cmd {
	s.busy("Deleting checkpoints for " + folder(project) + "...")
	request := &checkpointsv1.PruneRequest{Orphans: true, AllowListed: true, Allow: []string{project.GetHash()}, Profile: s.state.GetProfile()}
	return tui.Call(s.hub, func() (*checkpointsv1.PruneResponse, error) {
		return s.checkpoints.Prune(s.kit.Env.Ctx, request)
	}, func(pruned *checkpointsv1.PruneResponse) tea.Cmd {
		if pruned.GetErrors() > 0 || pruned.GetOrphans() == 0 {
			return tea.Batch(s.hub.Fail("Could not delete checkpoints for "+folder(project)+"; see the log for details."), s.load())
		}
		return tea.Batch(s.hub.Done("Deleted checkpoints for "+folder(project)+" and freed "+strs.Bytes(pruned.GetFreed())+"."), s.load())
	})
}

// whole parses a YAML setting value as an integer, converting durations to unit when non-zero.
func whole(value string, unit time.Duration) (int, bool) {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil || decoded == nil {
		return 0, false
	}
	if unit > 0 {
		length, ok := config.Length(decoded, unit)
		return int(length / unit), ok
	}
	switch n := decoded.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	}
	return 0, false
}

// errUnread is used when a settings error provides no reason.
var errUnread = errors.New("The settings service did not return a reason.")

// prune guides the user through selecting prune criteria and confirms deletion.
func (s *storage) prune() tea.Cmd {
	if s.missing != nil || s.keep == nil || s.limit == nil {
		return s.hub.Fail("Could not read Checkpoints options for prune. " + strs.Full(lang.Reason(cmp.Or(s.missing, errUnread))))
	}
	flow := s.kit.Flow(s.hub, "Prune checkpoints")
	orphans := s.orphans()
	if len(orphans) == 0 {
		return s.ages(flow, nil)
	}
	gone := strs.Count(len(orphans), "project")
	choices := []tui.Choice{
		{ID: "old", Title: "Old", Detail: "Checkpoints for long-untouched projects, then the oldest until all fit"},
		{ID: "both", Title: "Both", Detail: "Old checkpoints plus all checkpoints for " + gone + " with a missing folder"},
		{ID: "gone", Title: "Gone", Detail: "Only checkpoints for " + gone + " with a missing folder"},
	}
	return flow.Pick("Which checkpoints should go?", choices, "", func(choice tui.Choice) tea.Cmd {
		switch choice.ID {
		case "gone":
			return s.confirm(flow, s.request(0, 0, orphans))
		case "both":
			return s.ages(flow, orphans)
		}
		return s.ages(flow, nil)
	})
}

// ages prompts for retention days and max total size before confirming prune.
func (s *storage) ages(flow *tui.Flow, orphans []*checkpointsv1.Project) tea.Cmd {
	fields := []cards.Field{
		number("days", s.keep, s.days, "Days after a project's last checkpoint."),
		number("size", s.limit, s.megabytes, "Total size limit for all checkpoints, in MB."),
	}
	return flow.Ask("How old may checkpoints get, and how much disk may they take?", fields, "Prune", func(values map[string]string) tea.Cmd {
		days, _ := strconv.Atoi(strings.TrimSpace(values["days"]))
		limit, _ := strconv.Atoi(strings.TrimSpace(values["size"]))
		return s.confirm(flow, s.request(days, limit, orphans))
	})
}

// number builds a non-negative integer input field initialized from an option.
func number(id string, option *configv1.Setting, value int, what string) cards.Field {
	return cards.Field{ID: id, Label: option.GetTitle(), Kind: cards.FieldNumber, Value: strconv.Itoa(value), Help: what, Check: func(text string) string {
		if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n < 0 {
			return "Type a whole number, 0 or more."
		}
		return ""
	}}
}

// request builds a PruneRequest with the specified age, size, and orphan filters.
func (s *storage) request(days, megabytes int, orphans []*checkpointsv1.Project) *checkpointsv1.PruneRequest {
	request := &checkpointsv1.PruneRequest{RetentionDays: int32(days), MaxSizeMb: int32(megabytes), Orphans: len(orphans) > 0, AllowListed: true,
		Profile: s.state.GetProfile()}
	for _, project := range orphans {
		request.Allow = append(request.Allow, project.GetHash())
	}
	return request
}

// confirm summarizes the prune target and asks for confirmation, or notifies if nothing qualifies.
func (s *storage) confirm(flow *tui.Flow, request *checkpointsv1.PruneRequest) tea.Cmd {
	end := flow.End()
	var parts []string
	if days := int(request.GetRetentionDays()); days > 0 {
		parts = append(parts, "the checkpoints for projects untouched for "+strs.Count(days, "day"))
	}
	if gone := len(request.GetAllow()); request.GetOrphans() && gone > 0 {
		parts = append(parts, "every checkpoint for "+strs.Count(gone, "missing folder"))
	}
	what := strs.And(parts)
	if mb := int64(request.GetMaxSizeMb()); mb > 0 {
		fit := strs.Bytes(mb * 1024 * 1024)
		if what == "" {
			what = "the oldest checkpoints until all fit in " + fit
		} else {
			what += ", then the oldest until all fit in " + fit
		}
	}
	if what == "" {
		return tea.Batch(end, s.hub.Say("Nothing to prune.", cards.NoteInfo))
	}
	s.list.Confirm(cards.Question{Text: "Delete " + what + "? You can't roll back to them after this.", Verb: "Prune", Deletes: true},
		func() tea.Cmd { return s.run(request) })
	return end
}

// run executes the prune request and displays freed space.
func (s *storage) run(request *checkpointsv1.PruneRequest) tea.Cmd {
	s.busy("Pruning checkpoints...")
	return tui.Call(s.hub, func() (*checkpointsv1.PruneResponse, error) {
		return s.checkpoints.Prune(s.kit.Env.Ctx, request)
	}, func(pruned *checkpointsv1.PruneResponse) tea.Cmd {
		var parts []string
		if n := pruned.GetOrphans(); n > 0 {
			parts = append(parts, strs.Count(int(n), "missing folder"))
		}
		if n := pruned.GetStale(); n > 0 {
			parts = append(parts, strs.Count(int(n), "untouched project"))
		}
		text := "Freed " + strs.Bytes(pruned.GetFreed()) + "."
		if len(parts) > 0 {
			text = "Deleted checkpoints for " + strs.And(parts) + " and freed " + strs.Bytes(pruned.GetFreed()) + "."
		}
		if pruned.GetErrors() > 0 {
			return tea.Batch(s.hub.Fail(text+failures(pruned.GetErrors())), s.load())
		}
		return tea.Batch(s.hub.Done(text), s.load())
	})
}
