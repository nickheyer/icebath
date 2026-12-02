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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts of the checkpoints of a session and of the checkpoint storage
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
	{ID: "checkpoints.prune", Context: storageContext, Label: "prune", Doc: "Delete old checkpoints and those of projects that are gone", Default: []string{"p"}},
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
			Group:   tui.GroupSessions,
			Order:   30,
			Title:   "Rollback",
			Short:   "Restore files from a checkpoint",
			Slash:   []string{"rollback"},
			Usage:   "[list|diff [N]|<N> [file] [--all]]",
			Actions: rollbackKeys,
			Where:   map[string]string{rollbackContext: "checkpoints of the session"},
			Open:    c.rollback,
		},
		{
			ID:      "checkpoints",
			Group:   tui.GroupAbilities,
			Order:   120,
			Title:   "Checkpoints",
			Short:   "Free the disk space that checkpoints take",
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

// Said with the settings of checkpoints opened, when /rollback finds them off
const turnOn = "Checkpoints are off, so none were saved. Turn on Save to have the agent save one before it changes your files."

// Lists, diffs or restores the checkpoints of the session the focused chat shows
func (c *clients) rollback(kit *tui.Kit, argument string) tea.Cmd {
	shown, chat := kit.Focused().(tui.Sessioned)
	if !chat {
		return wm.Notify("Focus a chat first. Rollback restores the files of the chat in focus.", wm.Info)
	}
	session := shown.Session()
	// A chat nothing was sent in has no session, so nothing of it was saved
	if session == "" {
		return wm.Notify("This chat has no checkpoints yet. Send a message first.", wm.Info)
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
	// One file goes back as its key on the list puts it back; the whole project after the question the list asks
	if len(files) > 0 {
		return r.restore(nil, words[0], strings.Join(files, " "), all)
	}
	return r.open(func() tea.Cmd { return r.ask(words[0], all) })
}

// Checkpoints of one session in a list
type rollback struct {
	*clients
	kit     *tui.Kit
	session string
	// Profile the session runs on, which requests about it name
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.ListResponse
	// Titles of the tools by name, for the reasons that name the tool a checkpoint was saved before
	titles map[string]string
	loaded bool
	err    error
	// Count of the notes of work in flight the list put under it, so a read again on the person's word clears its own note alone
	noted int
	// Context of the reads made while the list is on screen, which ends as it leaves, and whether a read was dropped because it left,
	// which is made again once the list is back
	reads   func() context.Context
	dropped bool
}

// Opens the settings of checkpoints of the session's profile, the one in use when unnamed, saying what to turn on there
func (r *rollback) off(name string) tea.Cmd {
	return tea.Batch(r.kit.Open(configapp.Settings, profile.Join(name, checkpointsconfig.Key)), wm.Notify(turnOn, wm.Info))
}

// Says under the view of the hub that work is in flight, beside a spinner until its answer says how it went
func (r *rollback) busy(hub *cards.Hub, text string) {
	r.noted++
	hub.Busy(text)
}

// Dialog of its own a command that opens no list shows at once while it reads or restores, a spinner beside what it does until the page
// of what it came to takes the place of the one it shows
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

// What a command that opens no list comes to while the session's checkpoints are not on, read off the UI loop: why they could not be read,
// or their settings opened in place of the dialog the command waits in; nil while they are on
func (r *rollback) refused(hub *cards.Hub) func() tea.Cmd {
	response, err := r.checkpoints.List(r.kit.Env.Ctx, &checkpointsv1.ListRequest{SessionId: r.session, Profile: r.profile})
	switch {
	case err != nil:
		return func() tea.Cmd {
			return r.ended(hub, true, "Could not read the checkpoints. "+strs.Full(tui.Reason(err)), wm.Error)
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
		Intro: func() []string {
			var lines []string
			if refusal := r.state.GetRefusal(); refusal != "" {
				lines = append(lines, render.Warm(strs.Full(refusal), t))
			}
			if dir := r.state.GetDirectory(); dir != "" && len(r.state.GetCheckpoints()) > 0 {
				lines = append(lines, "Checkpoints of "+dir+", newest first. Restoring one puts your files back as they were then.")
			}
			return lines
		},
		Columns: []render.Column{{Right: true}, {}, {Flex: 1}, {}},
		Yield:   []int{3},
		Rows: func() [][]string {
			rows := make([][]string, len(r.state.GetCheckpoints()))
			for i, entry := range r.state.GetCheckpoints() {
				rows[i] = []string{strconv.Itoa(i + 1), render.When(entry.GetWhen().AsTime()), r.reason(entry.GetReason()), render.Dim(changed(entry), t)}
			}
			return rows
		},
		Detail: func(i int) []string { return r.detail(i) },
		// The checkpoints being read are waited for beside a spinner; checkpoints that are off open their settings in place of the list
		Empty: func() string {
			switch {
			case r.err != nil && r.state == nil:
				return "Could not read the checkpoints. " + strs.Full(tui.Reason(r.err)) + " " + r.kit.Env.Keys.Display("hub.refresh") + " tries again."
			case !r.loaded:
				return cards.Loading
			case !r.state.GetEnabled():
				return turnOn
			}
			return "No checkpoints of " + r.state.GetDirectory() + " yet. The agent saves one before it changes your files."
		},
		Banner: func() string {
			if r.err == nil || r.state == nil {
				return ""
			}
			return render.Warm("The checkpoints could not be read again, so the list shows what it held before. "+strs.Full(tui.Reason(r.err)), t)
		},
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
					Help: "The path of the file inside " + r.state.GetDirectory() + ", such as src/main.go."}, "Restore",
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

// Reads the checkpoints again on the person's word, saying so under the list until they come unless other work in flight says something
// there already; why they could not be read shows above the rows
func (r *rollback) reread() tea.Cmd {
	if r.hub.Waiting() {
		return r.load(nil)
	}
	r.busy(r.hub, "Reading the checkpoints…")
	mine := r.noted
	return r.read(nil, func() {
		if r.noted == mine && r.hub.Waiting() {
			r.hub.Quiet()
		}
	})
}

// Puts the checkpoint the reference names in hand and asks before restoring the project to it, the person's own edits too when all is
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

// Row of the checkpoint a reference names, by its number in the list or the start of its hash; -1 for none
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

// Question asked before a restore that takes back every change since the checkpoint, the person's own edits too
func everything(number string) cards.Question {
	return cards.Question{Text: "Restore checkpoint " + number + " with your own edits too? Every change since then and your last message are taken back.",
		Verb: "Restore all"}
}

// Files and lines a checkpoint changed against the one before it, empty for none
func changed(entry *checkpointsv1.Checkpoint) string {
	if entry.GetFiles() == 0 {
		return ""
	}
	return strs.Count(int(entry.GetFiles()), "file")
}

// Why a checkpoint was saved, in words: before a command, before a tool of the agent, before a rollback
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

// Lines under the list about a checkpoint beyond what its row says: its whole reason where the row cuts it, then when it was saved, what
// it changed and the command that restores it, then its folder and hash
func (r *rollback) detail(i int) []string {
	t := r.kit.Env.Theme
	entries := r.state.GetCheckpoints()
	if i < 0 || i >= len(entries) {
		return nil
	}
	entry := entries[i]
	var lines []string
	if r.list.Cut(i, 2) {
		lines = append(lines, r.reason(entry.GetReason())+".")
	}
	facts := []string{"Saved " + entry.GetWhen().AsTime().Local().Format("Jan 2 2006 at 15:04")}
	if files := entry.GetFiles(); files > 0 {
		facts = append(facts, fmt.Sprintf("%s changed since the checkpoint before it: %s added, %s removed", strs.Count(int(files), "file"),
			strs.Count(int(entry.GetInsertions()), "line"), strs.Count(int(entry.GetDeletions()), "line")))
	}
	facts = append(facts, "Also /rollback "+strconv.Itoa(i+1))
	lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
	return append(lines, render.Dim("In "+r.state.GetDirectory()+" · Hash "+entry.GetHash(), t))
}

// Reads the checkpoints, and the titles of the tools their reasons name, then runs then once they were read; opens the settings of
// checkpoints in place of the list when they are off
func (r *rollback) load(then func() tea.Cmd) tea.Cmd { return r.read(then, nil) }

// Reads the checkpoints and the titles of the tools their reasons name, then runs settled on the UI loop whatever came of it, and then once
// they were read and are on; opens the settings of checkpoints in place of the list when they are off
func (r *rollback) read(then func() tea.Cmd, settled func()) tea.Cmd {
	// A read for the list ends with the list leaving the screen; one made before the list is there runs with the app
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
			// The list left the screen while its checkpoints were read: the read stopped with it and what it answers is no answer, so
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
			r.err, r.loaded = err, true
			r.list.Refresh()
			if settled != nil {
				settled()
			}
			switch {
			case err == nil && !response.GetEnabled():
				return r.off(response.GetProfile())
			case err == nil && then != nil:
				return then()
			}
			return nil
		}
	})
}

// Pages what changed in the project since the checkpoint, the oldest kept when none is named: over the list, which says meanwhile that it
// reads them; for a command, which opens no list, in a dialog of its own shown at once with a spinner until they come, once the checkpoints
// are found to be on, their settings opened in its place when they are off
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
		r.busy(hub, doing+"…")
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
				return r.ended(hub, command, "Could not show the changes since "+since+". "+strs.Full(tui.Reason(err)), wm.Error)
			case response.GetHash() == "":
				return r.ended(hub, command, "There are no checkpoints of this folder yet.", wm.Info)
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
				// A dialog the person closed while the changes were read stays closed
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

// What changed since a checkpoint as its page shows it: the lines of the summary that are not blank, and every line of the diff with what
// it is, split off the UI loop as the diff was read. The page reads them painted in their colors and cut to its width, painted off the UI
// loop once for each width and look it is read at, so a diff of any length never holds the loop
type changes struct {
	env   *cards.Env
	page  *cards.Page
	since time.Time
	stat  []string
	patch []string
	kinds []diff.Kind
	// Lines as last painted and the width and look they were painted at, the width and look asked for last, and whether a painting runs
	shown   []string
	painted bool
	at      paintAt
	asked   paintAt
	running bool
}

// Width and look lines were painted at
type paintAt struct {
	w    int
	look theme.ID
}

// The summary and the diff a service answered, split into their lines, each line of the diff with what it is
func split(response *checkpointsv1.DiffResponse) *changes {
	c := &changes{}
	for _, line := range strings.Split(response.GetStat(), "\n") {
		if line != "" {
			c.stat = append(c.stat, line)
		}
	}
	c.patch = strings.Split(response.GetDiff(), "\n")
	c.kinds = diff.Kinds(c.patch)
	return c
}

// Lines of the page at the width: those painted at it in the look in use; those painted last while they are painted again; a spinner while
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

// Frame of the spinner the page shows until the lines were first painted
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

// The summary dimmed, then each line of the diff in the color of what it is, each cut to the width
func (c *changes) draw(w int, t theme.Theme) []string {
	out := make([]string, 0, len(c.stat)+1+len(c.patch))
	for _, line := range c.stat {
		out = append(out, render.Dim(render.Truncate(line, w, t), t))
	}
	if len(out) > 0 {
		out = append(out, "")
	}
	for i, line := range c.patch {
		out = append(out, paint(render.Truncate(line, w, t), line, c.kinds[i], t))
	}
	return out
}

// A diff line in the color of what it is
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

// Restores the project, or one file of it, to the checkpoint; a restore of the whole project also takes back the session's last message,
// so the agent doesn't remember changes rolled back. Over the list, which says meanwhile that it restores; for a command, which opens no
// list, in a dialog of its own shown at once with a spinner until it is done, once the checkpoints are found to be on, their settings
// opened in its place when they are off. What happened is paged, with the restore of the edits it kept on a key of its own
func (r *rollback) restore(hub *cards.Hub, checkpoint, file string, all bool) tea.Cmd {
	doing := "Restoring checkpoint " + checkpoint
	command := hub == nil
	var opened tea.Cmd
	if command {
		hub, opened = r.waiting("checkpoints:restored:"+r.session, doing, doing)
	} else {
		r.busy(hub, doing+"…")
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
				return r.ended(hub, command, "Could not restore checkpoint "+checkpoint+". "+strs.Full(tui.Reason(err)), wm.Error)
			}
			// Worded here, where the titles of the tools the list read are in hand
			lines := r.report(response)
			if took != "" {
				lines = append(lines, "", took)
			}
			kept := file == "" && response.GetSafe() && len(response.GetKeptEdits()) > 0
			owner := hub
			// Lines wrapped once for each width and look the page is read at
			var wrapped struct {
				at    paintAt
				ok    bool
				lines []string
			}
			page := cards.NewPage(r.kit.Env, cards.PageSpec{
				Title:   "Restored checkpoint " + checkpoint,
				Key:     "checkpoints:restored:" + r.session,
				Context: rollbackContext,
				Lines: func(w int) []string {
					if at := (paintAt{w: w, look: r.kit.Env.Theme.ID()}); !wrapped.ok || wrapped.at != at {
						var out []string
						for _, line := range lines {
							out = append(out, strings.Split(render.Wrap(line, max(w, 1)), "\n")...)
						}
						wrapped.at, wrapped.ok, wrapped.lines = at, true, out
					}
					return wrapped.lines
				},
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
				return hub.Swap(page)
			case command:
				// The dialog it waited in was closed meanwhile, and what the restore did is shown in one of its own all the same
				owner = r.kit.Hub(page.Key(), page)
				return r.kit.WM.ShowOverlay(owner)
			}
			hub.Quiet()
			// A restore asked for by the command has no list to read again
			if r.list != nil {
				return tea.Batch(hub.Push(page), r.load(nil))
			}
			return hub.Push(page)
		}
	}))
}

// What a restore did, as lines of the page titled with it: the file restored alone, why the checkpoint was saved, what was put back, what
// was kept and why, and what could not be removed
func (r *rollback) report(restored *checkpointsv1.RestoreResponse) []string {
	t := r.kit.Env.Theme
	files := func(heading string, paths []string) []string {
		if len(paths) == 0 {
			return nil
		}
		out := []string{"", render.Heading(heading, t)}
		for _, path := range paths {
			out = append(out, "  "+path)
		}
		return out
	}
	if restored.GetSafe() && len(restored.GetRestored()) == 0 && len(restored.GetKeptEdits()) > 0 {
		lines := []string{"Nothing was restored: you edited every file that changed since the checkpoint. Restore all puts those back too."}
		return append(lines, files("Your edits, kept", restored.GetKeptEdits())...)
	}
	var lines []string
	if file := restored.GetFile(); file != "" {
		lines = append(lines, "Only "+file+" was restored.")
	}
	if reason := strings.TrimSpace(restored.GetReason()); reason != "" {
		lines = append(lines, render.Dim("The checkpoint was saved "+strs.Lower(r.reason(reason))+".", t))
	}
	lines = append(lines, "A checkpoint of how your files were just before was saved, so you can undo this rollback.")
	lines = append(lines, files("Put back", restored.GetRestored())...)
	if edits := restored.GetKeptEdits(); len(edits) > 0 {
		lines = append(lines, files("Your edits, kept", edits)...)
		lines = append(lines, render.Dim("Restore all puts these back too.", t))
	}
	lines = append(lines, files("Kept as they are, too large for a checkpoint to hold", restored.GetKeptOversize())...)
	lines = append(lines, files("Could not be removed, so they are still there", restored.GetFailedDeletes())...)
	return lines
}

// Takes back the session's last message after a restore of its whole project: what became of it, as a line
func (r *rollback) takeBack() string {
	ctx := r.kit.Env.Ctx
	got, err := r.sessions.Get(ctx, &sessionsv1.GetRequest{Id: r.session, Profile: r.profile})
	if err != nil {
		return "Your last message was kept. " + strs.Full(tui.Reason(err))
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
		return "Your last message was kept. " + strs.Full(tui.Reason(err))
	}
	return "Took back your last message and the reply to it, " + strs.Count(int(edited.GetRemoved()), "message") +
		" in all, so the agent does not remember the changes you rolled back."
}

// Opens the checkpoint storage of the profile named, else of the one in use: what it takes by project, and the cleanups
func (c *clients) storage(kit *tui.Kit, argument string) tea.Cmd {
	name, _ := profile.Split(argument)
	return (&storage{clients: c, kit: kit, profile: name}).open()
}

// Checkpoint storage of a profile in a list of its projects
type storage struct {
	*clients
	kit *tui.Kit
	// Profile the storage was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	state   *checkpointsv1.StatusResponse
	// Checkpoints options of the profile that a prune starts from, how long checkpoints are kept and how much disk they may take, and why
	// they could not be read
	keep, limit *configv1.Setting
	missing     error
	// What those options come to for use, read with them: the days checkpoints are kept and the MB they may take
	days, megabytes int
	// Projects with checkpoints as last read, the one saved to last first, put in that order off the UI loop as they were read
	projects []*checkpointsv1.Project
	loaded   bool
	err      error
	// Count of the notes of work in flight the list put under it, so a read again on the person's word clears its own note alone
	noted int
	// Context of the reads made while the list is on screen, which ends as it leaves, and whether a read was dropped because it left,
	// which is made again once the list is back
	reads   func() context.Context
	dropped bool
}

// Projects with checkpoints, the one saved to last first
func sorted(projects []*checkpointsv1.Project) []*checkpointsv1.Project {
	projects = slices.Clone(projects)
	slices.SortStableFunc(projects, func(a, b *checkpointsv1.Project) int { return b.GetTouched().AsTime().Compare(a.GetTouched().AsTime()) })
	return projects
}

// Projects whose folder is gone
func (s *storage) orphans() []*checkpointsv1.Project {
	return slices.DeleteFunc(slices.Clone(s.state.GetProjects()), func(project *checkpointsv1.Project) bool { return project.GetExists() })
}

// Folder of a project, or what stands for one that is not known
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
		Intro:   s.intro,
		Columns: []render.Column{{Flex: 1}, {}, {}, {}},
		Yield:   []int{2},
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
		Detail: func(i int) []string { return s.detail(shown[i], s.list.Cut(i, 0), !s.list.Shows(2)) },
		// The storage being read is waited for beside a spinner
		Empty: func() string {
			switch {
			case connect.CodeOf(s.err) == connect.CodeNotFound:
				// A profile that is not there is not there on a second read either
				return "Could not read the checkpoint storage. " + strs.Full(tui.Reason(s.err))
			case s.err != nil && s.state == nil:
				return "Could not read the checkpoint storage. " + strs.Full(tui.Reason(s.err)) + " " + s.kit.Env.Keys.Display("hub.refresh") + " tries again."
			}
			return tui.Waiting(s.loaded, nil, "No checkpoints yet. While checkpoints are on, the agent saves one before it changes your files.")
		},
		Banner: func() string {
			if s.err == nil || s.state == nil {
				return ""
			}
			return render.Warm("The checkpoint storage could not be read again, so the list shows what it held before. "+strs.Full(tui.Reason(s.err)), t)
		},
		Free: map[string]bool{"checkpoints.prune": true, "checkpoints.clear.legacy": true, "checkpoints.clear": true, "hub.refresh": true},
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
					render.Bytes(s.state.GetLegacyBytes()) + ", and what they hold can't be brought back.", Verb: "Delete", Deletes: true}, s.clearLegacy)
				return nil
			},
			"checkpoints.clear": func(l *cards.List, _ int) tea.Cmd {
				if len(s.state.GetProjects()) == 0 && len(s.state.GetArchives()) == 0 {
					return nil
				}
				l.Confirm(cards.Question{Text: "Delete every checkpoint of every project? You can't roll back to any of them after this.", Verb: "Delete",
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

// Reads the storage again on the person's word, saying so under the list until it comes unless other work in flight says something there
// already; why it could not be read shows above the rows
func (s *storage) reread() tea.Cmd {
	if s.hub.Waiting() {
		return s.load()
	}
	s.busy("Reading the checkpoint storage…")
	mine := s.noted
	return s.read(func() {
		if s.noted == mine && s.hub.Waiting() {
			s.hub.Quiet()
		}
	})
}

// Lines above the projects: how much the checkpoints take, in the warm color when that is more than the disk limit with what to do, and
// where they are kept
func (s *storage) intro() []string {
	if !s.loaded || s.err != nil || (len(s.state.GetProjects()) == 0 && len(s.state.GetArchives()) == 0) {
		return nil
	}
	t := s.kit.Env.Theme
	said := "Checkpoints take " + render.Bytes(s.state.GetTotalBytes()) + " in all"
	if archives := len(s.state.GetArchives()); archives > 0 {
		said += ": " + render.Bytes(s.state.GetStoreBytes()) + " for your projects and " + render.Bytes(s.state.GetLegacyBytes()) + " in " +
			strs.Count(archives, "old archive")
	}
	lines := []string{said + "."}
	if limit := int64(s.megabytes) * 1024 * 1024; limit > 0 && s.state.GetStoreBytes() >= limit {
		lines = append(lines, render.Warm("That is more than the disk limit of "+render.Bytes(limit)+". Prune deletes the oldest checkpoints "+
			"of each project until they fit.", t))
	}
	return append(lines, render.Dim("They are kept in "+s.state.GetBase()+".", t))
}

// When a checkpoint of the project was saved last, in words
func (s *storage) last(project *checkpointsv1.Project) string {
	if project.GetTouched() == nil {
		return ""
	}
	return render.When(project.GetTouched().AsTime())
}

// Lines under the list about a project beyond what its row says: its whole folder where the row cuts it, when its checkpoints were saved
// last where the row has no room for it and first, and why a gone folder may only look gone
func (s *storage) detail(project *checkpointsv1.Project, cut, hidden bool) []string {
	t := s.kit.Env.Theme
	var lines []string
	if cut {
		lines = append(lines, folder(project))
	}
	var facts []string
	if hidden && project.GetTouched() != nil {
		facts = append(facts, "Last saved "+s.last(project))
	}
	if project.GetCreated() != nil {
		facts = append(facts, "First saved "+render.When(project.GetCreated().AsTime()))
	}
	if len(facts) > 0 {
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
	}
	if !project.GetExists() {
		lines = append(lines, render.Warm("Its folder may have been deleted, or its drive, share or VPN is not connected.", t))
	}
	return lines
}

// Reads the storage, then the Checkpoints options of the profile it is of
func (s *storage) load() tea.Cmd { return s.read(nil) }

// Reads the storage, then the Checkpoints options of the profile it is of, its projects put in the order the list shows them off the UI
// loop; settled runs on the UI loop once they were read, whatever came of it
func (s *storage) read(settled func()) tea.Cmd {
	// A read for the list ends with the list leaving the screen; one made before the list is there runs with the app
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
			// What a prune starts from and the limit warned of are the options as they are read for use, a number written as ${NAME}
			// the number its variable holds
			if missing == nil {
				days, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.Retention, 24*time.Hour)
			}
			if missing == nil {
				megabytes, missing = s.used(ctx, response.GetProfile(), checkpointsconfig.MaxTotalSize, 0)
			}
		}
		return func() tea.Cmd {
			// The list left the screen while its storage was read: the read stopped with it and what it answers is no answer, so it is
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
			s.err, s.loaded = err, true
			s.list.Refresh()
			if settled != nil {
				settled()
			}
			return nil
		}
	})
}

// Option of the profile as the settings service has it: its title, its value and the words for its zero value
func (s *storage) option(ctx context.Context, name, key string) (*configv1.Setting, error) {
	got, err := s.settings.Get(ctx, &configv1.GetRequest{Key: key, Profile: name})
	if err != nil {
		return nil, err
	}
	return got.GetSetting(), nil
}

// Whole number an option of the profile comes to for use, as whole reads it, zero when it holds none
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

// Deletes the archives of what the checkpoint folder held before checkpoints had a store of their own
func (s *storage) clearLegacy() tea.Cmd {
	s.busy("Deleting the old archives…")
	name := s.state.GetProfile()
	return tui.Call(s.hub, func() (*checkpointsv1.ClearLegacyResponse, error) {
		return s.checkpoints.ClearLegacy(s.kit.Env.Ctx, &checkpointsv1.ClearLegacyRequest{Profile: name})
	}, func(cleared *checkpointsv1.ClearLegacyResponse) tea.Cmd {
		text := "Deleted " + strs.Count(int(cleared.GetDeleted()), "old archive") + " and freed " + render.Bytes(cleared.GetFreed()) + "."
		if cleared.GetErrors() > 0 {
			return tea.Batch(s.hub.Fail(text+failures(cleared.GetErrors())), s.load())
		}
		return tea.Batch(s.hub.Done(text), s.load())
	})
}

// Deletes every checkpoint of the profile
func (s *storage) clear() tea.Cmd {
	s.busy("Deleting every checkpoint…")
	name := s.state.GetProfile()
	return tui.Call(s.hub, func() (*checkpointsv1.ClearResponse, error) {
		return s.checkpoints.Clear(s.kit.Env.Ctx, &checkpointsv1.ClearRequest{Profile: name})
	}, func(cleared *checkpointsv1.ClearResponse) tea.Cmd {
		return tea.Batch(s.hub.Done("Deleted every checkpoint and freed "+render.Bytes(cleared.GetFreed())+"."), s.load())
	})
}

// Deletes the checkpoints of one project whose folder is gone, and no other
func (s *storage) drop(project *checkpointsv1.Project) tea.Cmd {
	s.busy("Deleting the checkpoints of " + folder(project) + "…")
	request := &checkpointsv1.PruneRequest{Orphans: true, AllowListed: true, Allow: []string{project.GetHash()}, Profile: s.state.GetProfile()}
	return tui.Call(s.hub, func() (*checkpointsv1.PruneResponse, error) {
		return s.checkpoints.Prune(s.kit.Env.Ctx, request)
	}, func(pruned *checkpointsv1.PruneResponse) tea.Cmd {
		if pruned.GetErrors() > 0 || pruned.GetOrphans() == 0 {
			return tea.Batch(s.hub.Fail("Could not delete the checkpoints of "+folder(project)+". The log says why."), s.load())
		}
		return tea.Batch(s.hub.Done("Deleted the checkpoints of "+folder(project)+" and freed "+render.Bytes(pruned.GetFreed())+"."), s.load())
	})
}

// Whole number a setting holds, its YAML read as a length of time in unit when unit is set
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

// Said when the options were not read and the service gave no reason
var errUnread = errors.New("The settings service gave no reason.")

// Prune in steps: which checkpoints go when some projects' folders are gone, then how old checkpoints may get and how much disk they may
// take, starting from the Checkpoints options; a question before anything is deleted
func (s *storage) prune() tea.Cmd {
	if s.missing != nil || s.keep == nil || s.limit == nil {
		return s.hub.Fail("Could not read the Checkpoints options that a prune starts from. " + strs.Full(tui.Reason(cmp.Or(s.missing, errUnread))))
	}
	flow := s.kit.Flow(s.hub, "Prune checkpoints")
	orphans := s.orphans()
	if len(orphans) == 0 {
		return s.ages(flow, nil)
	}
	gone := strs.Count(len(orphans), "project")
	choices := []tui.Choice{
		{ID: "old", Title: "Old", Detail: "Those of projects untouched for a while, then the oldest until all fit"},
		{ID: "both", Title: "Both", Detail: "The old ones, and every checkpoint of the " + gone + " whose folder is gone"},
		{ID: "gone", Title: "Gone", Detail: "Every checkpoint of the " + gone + " whose folder is gone, nothing else"},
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

// Asks how old checkpoints may get and how much disk they may take, each field starting from its option; the projects whose folder is
// gone named go too
func (s *storage) ages(flow *tui.Flow, orphans []*checkpointsv1.Project) tea.Cmd {
	fields := []cards.Field{
		number("days", s.keep, s.days, "Days after a project's last checkpoint, such as 7."),
		number("size", s.limit, s.megabytes, "The most MB that all checkpoints may take, such as 500."),
	}
	return flow.Ask("How old may checkpoints get, and how much disk may they take?", fields, "Prune", func(values map[string]string) tea.Cmd {
		days, _ := strconv.Atoi(strings.TrimSpace(values["days"]))
		limit, _ := strconv.Atoi(strings.TrimSpace(values["size"]))
		return s.confirm(flow, s.request(days, limit, orphans))
	})
}

// Field of a whole number a prune starts from an option with: the option's title, its value, and under it what to type, that it starts at
// the setting, and what 0 means in the option's own words
func number(id string, option *configv1.Setting, value int, what string) cards.Field {
	help := what + " It starts at your setting."
	if zero := option.GetZero(); zero != "" {
		help += "\n" + cmp.Or(strings.TrimSpace(option.GetZeroValue()), "0") + " means: " + zero + "."
	}
	return cards.Field{ID: id, Label: option.GetTitle(), Kind: cards.FieldNumber, Value: strconv.Itoa(value), Help: help, Check: func(text string) string {
		if n, err := strconv.Atoi(strings.TrimSpace(text)); err != nil || n < 0 {
			return "Type a whole number, 0 or more."
		}
		return ""
	}}
}

// Prune of the profile's checkpoints older than the days, then of the oldest beyond the megabytes, and of the projects whose folder is gone
// named
func (s *storage) request(days, megabytes int, orphans []*checkpointsv1.Project) *checkpointsv1.PruneRequest {
	request := &checkpointsv1.PruneRequest{RetentionDays: int32(days), MaxSizeMb: int32(megabytes), Orphans: len(orphans) > 0, AllowListed: true,
		Profile: s.state.GetProfile()}
	for _, project := range orphans {
		request.Allow = append(request.Allow, project.GetHash())
	}
	return request
}

// Ends the prune's steps and asks before it deletes, saying what goes; says so instead when the numbers keep every checkpoint
func (s *storage) confirm(flow *tui.Flow, request *checkpointsv1.PruneRequest) tea.Cmd {
	end := flow.End()
	var parts []string
	if days := int(request.GetRetentionDays()); days > 0 {
		parts = append(parts, "the checkpoints of projects untouched for "+strs.Count(days, "day"))
	}
	if gone := len(request.GetAllow()); request.GetOrphans() && gone > 0 {
		parts = append(parts, "every checkpoint of "+strs.Count(gone, "gone folder"))
	}
	what := strs.And(parts)
	if mb := int64(request.GetMaxSizeMb()); mb > 0 {
		fit := render.Bytes(mb * 1024 * 1024)
		if what == "" {
			what = "the oldest checkpoints until all fit in " + fit
		} else {
			what += ", then the oldest until all fit in " + fit
		}
	}
	if what == "" {
		return tea.Batch(end, s.hub.Say("Nothing to prune: "+s.keep.GetTitle()+" is "+s.keep.GetZero()+" and "+s.limit.GetTitle()+" is "+
			s.limit.GetZero()+".", cards.NoteInfo))
	}
	s.list.Confirm(cards.Question{Text: "Delete " + what + "? You can't roll back to them after this.", Verb: "Prune", Deletes: true},
		func() tea.Cmd { return s.run(request) })
	return end
}

// Runs a cleanup and says what it deleted and freed
func (s *storage) run(request *checkpointsv1.PruneRequest) tea.Cmd {
	s.busy("Pruning checkpoints…")
	return tui.Call(s.hub, func() (*checkpointsv1.PruneResponse, error) {
		return s.checkpoints.Prune(s.kit.Env.Ctx, request)
	}, func(pruned *checkpointsv1.PruneResponse) tea.Cmd {
		var parts []string
		if n := pruned.GetOrphans(); n > 0 {
			parts = append(parts, strs.Count(int(n), "gone folder"))
		}
		if n := pruned.GetStale(); n > 0 {
			parts = append(parts, strs.Count(int(n), "untouched project"))
		}
		text := "Freed " + render.Bytes(pruned.GetFreed()) + "."
		if len(parts) > 0 {
			text = "Deleted the checkpoints of " + strs.And(parts) + " and freed " + render.Bytes(pruned.GetFreed()) + "."
		}
		if pruned.GetErrors() > 0 {
			return tea.Batch(s.hub.Fail(text+failures(pruned.GetErrors())), s.load())
		}
		return tea.Batch(s.hub.Done(text), s.load())
	})
}
