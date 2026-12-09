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

// Keymap contexts for a session's checkpoints and for the checkpoint storage
const (
	rollbackContext = "checkpoints.rollback"
	storageContext  = "checkpoints.storage"
)

var rollbackKeys = []keys.Action{
	{ID: "checkpoints.restore", Context: rollbackContext, Label: "restore", Doc: "Undo the agent's changes since the checkpoint, keeping your edits", Default: []string{"enter"}},
	{ID: "checkpoints.restore.all", Context: rollbackContext, Label: "restore all", Doc: "Restore every file changed since the checkpoint, your edits too", Default: []string{"a"}},
	{ID: "checkpoints.diff", Context: rollbackContext, Label: "changes", Doc: "Show what changed since the checkpoint", Default: []string{"d"}},
	{ID: "checkpoints.file", Context: rollbackContext, Label: "file", Doc: "Restore one file from the checkpoint", Default: []string{"f"}},
	{ID: "checkpoints.session", Context: rollbackContext, Label: "overall", Doc: "Show everything changed since the oldest checkpoint kept", Default: []string{"s"}},
}

var storageKeys = []keys.Action{
	{ID: "checkpoints.prune", Context: storageContext, Label: "prune", Doc: "Delete old checkpoints and checkpoints for deleted projects", Default: []string{"p"}},
	{ID: "checkpoints.clear.legacy", Context: storageContext, Label: "clear archives", Doc: "Delete the archives left from the old checkpoint folder", Default: []string{"l"}},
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

// Said when /rollback finds checkpoints off, with the checkpoint settings opened
const turnOn = "Checkpoints are off, so none were saved. Turn on Save to have the agent save one before it changes your files."

// Lists, diffs or restores the checkpoints for the session in the focused window
func (c *clients) rollback(kit *tui.Kit, argument string) tea.Cmd {
	shown, chat := kit.Focused().(tui.Sessioned)
	if !chat {
		return wm.Notify("Focus a session first. Rollback restores the focused session's files.", wm.Info)
	}
	session := shown.Session()
	// A new window where nothing was sent yet has no session, so it has no checkpoints
	if session == "" {
		return wm.Notify("This session has no checkpoints yet. Send a message first.", wm.Info)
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
	// One file goes back as its key on the list puts it back. The whole project after the question the list asks
	if len(files) > 0 {
		return r.restore(nil, words[0], strings.Join(files, " "), all)
	}
	return r.open(func() tea.Cmd { return r.ask(words[0], all) })
}

// One session's checkpoints in a list
type rollback struct {
	*clients
	kit     *tui.Kit
	session string
	// The profile the session runs on, named in every request about the session
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.ListResponse
	// Titles of the tools by name, for the reasons that name the tool a checkpoint was saved before
	titles map[string]string
	loaded bool
	err    error
	// Count of in-flight work notes the list put under it, so a read the user asks for clears only its own note
	noted int
	// Context for reads made while the list is on screen, which ends when the list leaves, and whether a read was dropped because the
	// list left, which is then made again once the list is back
	reads   func() context.Context
	dropped bool
}

// Opens the checkpoint settings for the session profile, or for the profile in use when the name is empty, and says what to turn on there
func (r *rollback) off(name string) tea.Cmd {
	return tea.Batch(r.kit.Open(configapp.Settings, profile.Join(name, checkpointsconfig.Key)), wm.Notify(turnOn, wm.Info))
}

// Says under the hub view that work is in flight, beside a spinner until its answer says how it went
func (r *rollback) busy(hub *cards.Hub, text string) {
	r.noted++
	hub.Busy(text)
}

// A separate dialog shown at once by a command without a list while it reads or restores. It shows a spinner beside the work until the
// result page takes its place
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

// The outcome for a command without a list when the session checkpoints are off or unreadable, read off the UI loop: why they could not
// be read, or the checkpoint settings opened in place of the waiting dialog. Returns nil while checkpoints are on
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

// Ends a read or a restore that has nothing to page: says why under the list, or for a command closes the dialog it waited in and says it
// in a toast
func (r *rollback) ended(hub *cards.Hub, command bool, text string, level wm.Level) tea.Cmd {
	switch {
	case command:
		return tea.Batch(r.kit.WM.DismissCard(hub), wm.Notify(text, level))
	case level == wm.Error:
		return hub.Fail(text)
	}
	return hub.Say(text, cards.NoteInfo)
}

// Opens the list over the screen, then runs then once the checkpoints were read and are on
func (r *rollback) open(then func() tea.Cmd) tea.Cmd {
	t := r.kit.Env.Theme
	r.list = cards.NewList(r.kit.Env, cards.ListSpec{
		Title:   "Rollback",
		Glyph:   t.Glyphs.Jobs,
		Key:     "checkpoints:rollback",
		Context: rollbackContext,
		Primary: "checkpoints.restore",
		Free:    map[string]bool{"checkpoints.session": true, "hub.refresh": true},
		// The frame's trailer shows the checkpoints' folder.
		Status: func() string {
			if dir := r.state.GetDirectory(); dir != "" {
				return "For " + dir
			}
			return ""
		},
		Columns: []render.Column{{Right: true}, {}, {Flex: 1}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(r.state.GetCheckpoints()))
			for i, entry := range r.state.GetCheckpoints() {
				rows[i] = []string{strconv.Itoa(i + 1), strs.When(entry.GetWhen().AsTime()), r.reason(entry.GetReason()), render.Dim(changed(entry), t)}
			}
			return rows
		},
		Facts: func(i int) []render.Fact { return r.facts(i) },
		// The list waits for the checkpoints beside a spinner. Checkpoints that are off open their settings in place of the list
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

// Reads the checkpoints again once the list is back on screen after a read was dropped because it had left
func (r *rollback) back() tea.Cmd {
	if !r.dropped {
		return nil
	}
	r.dropped = false
	return r.load(nil)
}

// reread reads the checkpoints again because the user asked, with a spinner in the hub's foot until they arrive unless other work in
// flight already shows a spinner. A failed read raises its reason as a toast.
func (r *rollback) reread() tea.Cmd {
	if r.hub.Waiting() {
		return r.load(nil)
	}
	r.busy(r.hub, "Reading the checkpoints...")
	mine := r.noted
	return r.read(nil, func() {
		if r.noted == mine && r.hub.Waiting() {
			r.hub.Quiet()
		}
	})
}

// Selects the checkpoint the reference names and asks before restoring the project to it, the user's own edits too when all is
// set: a restore takes back the last message and its reply
func (r *rollback) ask(reference string, all bool) tea.Cmd {
	i := r.index(reference)
	if i < 0 {
		return r.hub.Fail("There is no checkpoint " + reference + " of " + r.state.GetDirectory() + ".")
	}
	r.list.Select(i)
	number := strconv.Itoa(i + 1)
	q := cards.Question{Text: "Restore checkpoint " + number + "? The agent's changes since then and your last message are taken back, and your " +
		"own edits stay.", Verb: "Restore"}
	if all {
		q = everything(number)
	}
	r.list.Confirm(q, func() tea.Cmd { return r.restore(r.hub, number, "", all) })
	return nil
}

// Index of the checkpoint a reference names, by its number in the list or the start of its hash, or -1 when no checkpoint matches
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

// Question asked before a restore that takes back every change since the checkpoint, the user's own edits too
func everything(number string) cards.Question {
	return cards.Question{Text: "Restore checkpoint " + number + " with your own edits too? Every change since then and your last message are taken back.",
		Verb: "Restore all"}
}

// Count of files a checkpoint changed against the previous checkpoint, empty when it changed nothing
func changed(entry *checkpointsv1.Checkpoint) string {
	if entry.GetFiles() == 0 {
		return ""
	}
	return strs.Count(int(entry.GetFiles()), "file")
}

// Why a checkpoint was saved, in words: before a command, before an agent tool, before a rollback
func (r *rollback) reason(text string) string {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "No reason saved"
	case strings.HasPrefix(text, "before terminal: "):
		return "Before the command " + strings.TrimPrefix(text, "before terminal: ")
	case strings.HasPrefix(text, "pre-rollback"):
		if _, to, ok := strings.Cut(text, "restoring to "); ok {
			return "Before the rollback to " + strings.TrimSuffix(to, ")")
		}
		return "Before a rollback"
	case strings.HasPrefix(text, "before "):
		name := strings.TrimPrefix(text, "before ")
		return "Before the agent used " + cmp.Or(r.titles[name], name)
	}
	return strs.Capital(text)
}

// facts returns a checkpoint's labeled values: when it was saved, what it changed since the one before it, the command that restores it,
// its folder and its hash.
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
		{Label: "Command", Value: "/rollback " + strconv.Itoa(i+1)}, {Label: "Folder", Value: r.state.GetDirectory()}, {Label: "Hash", Value: entry.GetHash()}}
}

// Reads the checkpoints, and the titles of the tools their reasons name, then runs then once they were read. Opens the checkpoint
// settings in place of the list when checkpoints are off
func (r *rollback) load(then func() tea.Cmd) tea.Cmd { return r.read(then, nil) }

// read reads the checkpoints and the titles of the tools in their reasons, then runs settled on the UI loop for any outcome, and
// then once they were read and are on. It opens the checkpoint settings in place of the list when checkpoints are off. A failed read
// raises its reason as a toast on a read the user asked for, which passes settled, and on the first failure after a good read.
func (r *rollback) read(then func() tea.Cmd, settled func()) tea.Cmd {
	// A read for the list ends with the list leaving the screen. One made before the list is there runs with the app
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
			// The list left the screen while its checkpoints were read: the read stopped with it and its answer is dropped, so
			// they are read again once the list is back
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

// Pages what changed in the project since the checkpoint, or since the oldest checkpoint kept when none is named. The list shows a note
// while the changes are read. A command without a list shows a separate dialog with a spinner at once, checks that checkpoints are on, and
// opens the checkpoint settings in place of that dialog when checkpoints are off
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
				return r.ended(hub, command, "There are no checkpoints for this folder yet.", wm.Info)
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
				// A dialog the user closed while the changes were read stays closed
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

// The changes since a checkpoint for its page: the summary lines that are not blank, and every diff line with its kind, split off the UI
// loop when the diff was read. The page reads them painted in their colors and cut to its width. Painting runs off the UI loop once for
// each width and look the page asks for, so a diff of any length never blocks the loop
type changes struct {
	env   *cards.Env
	page  *cards.Page
	since time.Time
	stat  []string
	patch []string
	kinds []diff.Kind
	// Lines as last painted with their width and look, the width and look asked for last, and whether a painting runs
	shown   []string
	painted bool
	at      paintAt
	asked   paintAt
	running bool
}

// The width and look used to paint lines
type paintAt struct {
	w    int
	look theme.ID
}

// The summary and the diff a service answered, split into their lines, with the kind of each diff line
func split(response *checkpointsv1.DiffResponse) *changes {
	c := &changes{}
	for _, line := range strings.Split(response.GetStat(), "\n") {
		if line != "" {
			c.stat = append(c.stat, line)
		}
	}
	c.patch = strings.Split(response.GetDiff(), "\n")
	c.kinds = diff.Kinds(c.patch)
	for i, line := range c.patch {
		c.patch[i] = render.Untab(line)
	}
	return c
}

// Lines of the page at the width: those painted at it in the look in use. Those painted last while they are painted again. A spinner while
// none were painted yet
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

// The spinner frame the page shows until the lines are first painted
func (c *changes) frame() (int, bool) {
	if c.painted {
		return -1, false
	}
	return cards.SpinFrame(c.since), true
}

// Paints the lines at the width and look asked off the UI loop, one painting at a time: what is asked while one runs is painted once it
// ended. The page takes the lines on the UI loop, and only it draws again for them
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

// The summary dimmed, then each diff line in the color for its kind, each wrapped to the width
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

// A diff line in the color for its kind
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

// Restores the project, or one file in it, to the checkpoint. A whole-project restore also takes back the session's last message, so the
// agent doesn't remember changes rolled back. The list shows a note while the restore runs. A command without a list shows a separate
// dialog with a spinner at once, checks that checkpoints are on, and opens the checkpoint settings in place of that dialog when checkpoints
// are off. The result is paged, and a key on that page restores the edits the restore kept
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
		if err == nil && file == "" && (len(response.GetRestored()) > 0 || !response.GetSafe()) {
			took = r.takeBack()
		}
		return func() tea.Cmd {
			if err != nil {
				return r.ended(hub, command, "Could not restore checkpoint "+checkpoint+". "+strs.Full(lang.Reason(err)), wm.Error)
			}
			// The outcome and the last message's fate are raised once as a toast. The page lists the files that the restore put back and
			// kept, worded here because this code has the tool titles that the list read
			said := "Restored checkpoint " + checkpoint + "."
			if response.GetSafe() && len(response.GetRestored()) == 0 && len(response.GetKeptEdits()) > 0 {
				said = "Nothing was restored from checkpoint " + checkpoint + " because you edited every file changed after it was saved."
			}
			done := wm.Notify(strings.TrimSpace(said+" "+took), wm.Info)
			lines := r.report(response)
			kept := file == "" && response.GetSafe() && len(response.GetKeptEdits()) > 0
			owner := hub
			page := cards.NewPage(r.kit.Env, cards.PageSpec{
				Title:   "Restored checkpoint " + checkpoint,
				Key:     "checkpoints:restored:" + r.session,
				Context: rollbackContext,
				Lines:   func(int) []string { return lines },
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
				// The dialog it waited in was closed meanwhile, and what the restore did is shown in one of its own all the same
				owner = r.kit.Hub(page.Key(), page)
				return tea.Batch(r.kit.WM.ShowOverlay(owner), done)
			}
			hub.Quiet()
			// A restore asked for by the command has no list to read again
			if r.list != nil {
				return tea.Batch(hub.Push(page), r.load(nil), done)
			}
			return tea.Batch(hub.Push(page), done)
		}
	}))
}

// report returns the lines of the page titled with a restore: the only file restored, why the checkpoint was saved, what was put back,
// what was kept and why, and what could not be removed. The outcome itself is a toast.
func (r *rollback) report(restored *checkpointsv1.RestoreResponse) []string {
	t := r.kit.Env.Theme
	files := func(heading string, paths []string) []string { return render.Section(heading, paths, t) }
	if restored.GetSafe() && len(restored.GetRestored()) == 0 && len(restored.GetKeptEdits()) > 0 {
		return render.Blocks(files("Your edits, kept", restored.GetKeptEdits()), []string{render.Dim("Restore all puts these back too.", t)})
	}
	var lines []string
	if file := restored.GetFile(); file != "" {
		lines = append(lines, "Only "+file+" was restored.")
	}
	if reason := strings.TrimSpace(restored.GetReason()); reason != "" {
		lines = append(lines, render.Dim("The checkpoint was saved "+strs.Lower(r.reason(reason))+".", t))
	}
	lines = append(lines, "Your files were saved in a new checkpoint first, so you can undo this rollback.")
	var kept []string
	if edits := restored.GetKeptEdits(); len(edits) > 0 {
		kept = append(files("Your edits, kept", edits), render.Dim("Restore all puts these back too.", t))
	}
	return render.Blocks(lines, files("Restored", restored.GetRestored()), kept, files("Not restored, too large for a checkpoint",
		restored.GetKeptOversize()), files("Could not be removed, so they are still there", restored.GetFailedDeletes()))
}

// Takes back the session's last message after a whole-project restore, and returns a line saying what happened to that message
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
	return "Took back your last message and the reply to it, " + strs.Count(int(edited.GetRemoved()), "message") +
		" in all, so the agent does not remember the changes you rolled back."
}

// Opens the checkpoint storage for the named profile, or for the profile in use: the space it takes by project, and the cleanups
func (c *clients) storage(kit *tui.Kit, argument string) tea.Cmd {
	name, _ := profile.Split(argument)
	return (&storage{clients: c, kit: kit, profile: name}).open()
}

// A profile's checkpoint storage in a list of its projects
type storage struct {
	*clients
	kit *tui.Kit
	// The profile this storage view shows, or the profile in use when the field is empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.StatusResponse
	// The profile's Checkpoints options a prune starts from, for how long checkpoints are kept and how much disk they may take, and the
	// error when they could not be read
	keep, limit *configv1.Setting
	missing     error
	// What those options come to for use, read with them: the days checkpoints are kept and the MB they may take
	days, megabytes int
	// Projects with checkpoints as last read, the most recently saved first, sorted off the UI loop when they were read
	projects []*checkpointsv1.Project
	loaded   bool
	err      error
	// Count of in-flight work notes the list put under it, so a read the user asks for clears only its own note
	noted int
	// Context for reads made while the list is on screen, which ends when the list leaves, and whether a read was dropped because the
	// list left, which is then made again once the list is back
	reads   func() context.Context
	dropped bool
}

// Projects with checkpoints, the most recently saved first
func sorted(projects []*checkpointsv1.Project) []*checkpointsv1.Project {
	projects = slices.Clone(projects)
	slices.SortStableFunc(projects, func(a, b *checkpointsv1.Project) int { return b.GetTouched().AsTime().Compare(a.GetTouched().AsTime()) })
	return projects
}

// Projects with a missing folder
func (s *storage) orphans() []*checkpointsv1.Project {
	return slices.DeleteFunc(slices.Clone(s.state.GetProjects()), func(project *checkpointsv1.Project) bool { return project.GetExists() })
}

// The project folder, or Unknown folder when it is not known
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
			shown = s.projects
			rows := make([][]string, len(shown))
			for i, project := range shown {
				state := ""
				if !project.GetExists() {
					state = render.Warm("Folder is gone", t)
				}
				rows[i] = []string{folder(project), strs.Count(int(project.GetCommits()), "checkpoint"), render.Dim(s.last(project), t), state}
			}
			return rows
		},
		Detail: func(i int) []string { return s.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return s.facts(shown[i], !s.list.Shows(2)) },
		// The list waits for the storage beside a spinner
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
				l.Confirm(cards.Question{Text: "Delete the " + strs.Count(int(project.GetCommits()), "checkpoint") + " of " + filepath.Base(folder(project)) +
					", whose folder is gone? You can't roll back to them after this.", Verb: "Delete", Deletes: true}, func() tea.Cmd { return s.drop(project) })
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

// Reads the storage again once the list is back on screen after a read was dropped because it had left
func (s *storage) back() tea.Cmd {
	if !s.dropped {
		return nil
	}
	s.dropped = false
	return s.load()
}

// Says under the list that work is in flight, beside a spinner until its answer says how it went
func (s *storage) busy(text string) {
	s.noted++
	s.hub.Busy(text)
}

// reread reads the storage again because the user asked, with a spinner in the hub's foot until it arrives unless other work in flight
// already shows a spinner. A failed read raises its reason as a toast.
func (s *storage) reread() tea.Cmd {
	if s.hub.Waiting() {
		return s.load()
	}
	s.busy("Reading the checkpoint storage...")
	mine := s.noted
	return s.read(func() {
		if s.noted == mine && s.hub.Waiting() {
			s.hub.Quiet()
		}
	})
}

// status returns the frame's trailer: the space checkpoints take in all and their folder, then the space old archives take when there are
// any.
func (s *storage) status() string {
	if !s.loaded || s.err != nil || (len(s.state.GetProjects()) == 0 && len(s.state.GetArchives()) == 0) {
		return ""
	}
	status := strs.Bytes(s.state.GetTotalBytes()) + " in " + s.state.GetBase()
	if archives := len(s.state.GetArchives()); archives > 0 {
		status += " · " + strs.Bytes(s.state.GetLegacyBytes()) + " in " + strs.Count(archives, "old archive")
	}
	return status
}

// When the last checkpoint for the project was saved, in words
func (s *storage) last(project *checkpointsv1.Project) string {
	if project.GetTouched() == nil {
		return ""
	}
	return strs.When(project.GetTouched().AsTime())
}

// detail returns the lines under the list about a project: why a missing folder may only look missing. Its facts follow.
func (s *storage) detail(project *checkpointsv1.Project) []string {
	var lines []string
	if !project.GetExists() {
		lines = append(lines, render.Warm("Its folder may have been deleted, or its drive, share or VPN is not connected.", s.kit.Env.Theme))
	}
	return lines
}

// facts returns a project's labeled values: when its last checkpoint was saved where the row has no room for it, and when its first was.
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

// Reads the storage, then the Checkpoints options for its profile
func (s *storage) load() tea.Cmd { return s.read(nil) }

// read reads the storage, then the profile's Checkpoints options, and puts its projects in the list's order off the UI loop. Settled runs
// on the UI loop once they were read, for any outcome. A failed read raises its reason as a toast on a read the user asked for, which
// passes settled, and on the first failure after a good read.
func (s *storage) read(settled func()) tea.Cmd {
	// A read for the list ends with the list leaving the screen. One made before the list is there runs with the app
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
			// The prune start values and the limit in warnings are the options as they are read for use, so a number written as ${NAME}
			// becomes the value of that variable
			if missing == nil {
				days, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.Retention, 24*time.Hour)
			}
			if missing == nil {
				megabytes, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.MaxTotalSize, 0)
			}
		}
		return func() tea.Cmd {
			// The list left the screen while its storage was read: the read stopped with it and its answer is dropped, so the storage is
			// read again once the list is back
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

// A profile option from the settings service: its title, its value and the words for its zero value
func (s *storage) option(ctx context.Context, name, key string) (*configv1.Setting, error) {
	got, err := s.settings.Get(ctx, &configv1.GetRequest{Key: key, Profile: name})
	if err != nil {
		return nil, err
	}
	return got.GetSetting(), nil
}

// The whole number a profile option resolves to for use, parsed by whole, or zero when the option has no number
func (s *storage) used(ctx context.Context, name, key string, unit time.Duration) (int, error) {
	value, err := app.Used(ctx, s.settings, key, name)
	if err != nil {
		return 0, err
	}
	n, _ := whole(value, unit)
	return n, nil
}

// Sentence of what a cleanup could not delete, empty when it deleted everything
func failures(failed int32) string {
	if failed == 0 {
		return ""
	}
	return " " + strs.Number(float64(failed)) + " could not be deleted. The log says why."
}

// Deletes the old archives left in the checkpoint folder from before checkpoints had their own store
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

// Deletes every checkpoint for the profile
func (s *storage) clear() tea.Cmd {
	s.busy("Deleting every checkpoint...")
	name := s.state.GetProfile()
	return tui.Call(s.hub, func() (*checkpointsv1.ClearResponse, error) {
		return s.checkpoints.Clear(s.kit.Env.Ctx, &checkpointsv1.ClearRequest{Profile: name})
	}, func(cleared *checkpointsv1.ClearResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Deleted every checkpoint and freed "+strs.Bytes(cleared.GetFreed())+"."), s.load())
	})
}

// Deletes the checkpoints for just one project with a missing folder
func (s *storage) drop(project *checkpointsv1.Project) tea.Cmd {
	s.busy("Deleting the checkpoints for " + folder(project) + "...")
	request := &checkpointsv1.PruneRequest{Orphans: true, AllowListed: true, Allow: []string{project.GetHash()}, Profile: s.state.GetProfile()}
	return tui.Call(s.hub, func() (*checkpointsv1.PruneResponse, error) {
		return s.checkpoints.Prune(s.kit.Env.Ctx, request)
	}, func(pruned *checkpointsv1.PruneResponse) tea.Cmd {
		if pruned.GetErrors() > 0 || pruned.GetOrphans() == 0 {
			return tea.Batch(s.hub.Fail("Could not delete the checkpoints for "+folder(project)+". The log says why."), s.load())
		}
		return tea.Batch(s.hub.Done("Deleted the checkpoints for "+folder(project)+" and freed "+strs.Bytes(pruned.GetFreed())+"."), s.load())
	})
}

// The whole number in a setting value, reading the YAML as a length of time in unit when unit is set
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

// Said when the options were not read and the service did not say why
var errUnread = errors.New("The settings service did not give a reason.")

// Prune in steps: which checkpoints go when some projects' folders are gone, then how old checkpoints may get and how much disk they may
// take, starting from the Checkpoints options. A question before anything is deleted
func (s *storage) prune() tea.Cmd {
	if s.missing != nil || s.keep == nil || s.limit == nil {
		return s.hub.Fail("Could not read the Checkpoints options for a prune. " + strs.Full(lang.Reason(cmp.Or(s.missing, errUnread))))
	}
	flow := s.kit.Flow(s.hub, "Prune checkpoints")
	orphans := s.orphans()
	if len(orphans) == 0 {
		return s.ages(flow, nil)
	}
	gone := strs.Count(len(orphans), "project")
	choices := []tui.Choice{
		{ID: "old", Title: "Old", Detail: "Checkpoints for long-untouched projects, then the oldest until all fit"},
		{ID: "both", Title: "Both", Detail: "Old checkpoints, plus every checkpoint for the " + gone + " with a missing folder"},
		{ID: "gone", Title: "Gone", Detail: "Only the checkpoints for the " + gone + " with a missing folder"},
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

// Asks how old checkpoints may get and how much disk they may take, with each field starting from its option. The named projects with a
// missing folder go too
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

// A whole-number prune field that starts from an option: the option title, its value, and under it what to type
func number(id string, option *configv1.Setting, value int, what string) cards.Field {
	return cards.Field{ID: id, Label: option.GetTitle(), Kind: cards.FieldNumber, Value: strconv.Itoa(value), Help: what, Check: func(text string) string {
		if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n < 0 {
			return "Type a whole number, 0 or more."
		}
		return ""
	}}
}

// A prune request for the profile checkpoints older than the days, then for the oldest beyond the megabytes, and for the named projects
// with a missing folder
func (s *storage) request(days, megabytes int, orphans []*checkpointsv1.Project) *checkpointsv1.PruneRequest {
	request := &checkpointsv1.PruneRequest{RetentionDays: int32(days), MaxSizeMb: int32(megabytes), Orphans: len(orphans) > 0, AllowListed: true,
		Profile: s.state.GetProfile()}
	for _, project := range orphans {
		request.Allow = append(request.Allow, project.GetHash())
	}
	return request
}

// Ends the prune's steps and asks before it deletes, saying what goes. Says so instead when the numbers keep every checkpoint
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

// Runs a cleanup and says what it deleted and freed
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
			text = "Deleted the checkpoints for " + strs.And(parts) + " and freed " + strs.Bytes(pruned.GetFreed()) + "."
		}
		if pruned.GetErrors() > 0 {
			return tea.Batch(s.hub.Fail(text+failures(pruned.GetErrors())), s.load())
		}
		return tea.Batch(s.hub.Done(text), s.load())
	})
}
