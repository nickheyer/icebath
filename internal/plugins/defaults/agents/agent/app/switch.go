package app

import (
	"cmp"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Wait before the Ongoing stream is opened again after it ended, doubled each time it fails up to the most
const (
	ongoingPause     = time.Second
	ongoingPauseMost = 30 * time.Second
)

// Relation of a session a subagent runs in
const relationSubagent = "subagent"

// The sessions the server runs, as its Ongoing stream says: the one source of what runs, which the sessions list, the bar and the
// subagent views read
type registry struct {
	desk *desk
	// Sessions by id, and their ids in the order the server listed them
	live  map[string]*agentv1.LiveSession
	order []string
	// Count that moves with every change of the sessions, which what is drawn of them is kept by
	version uint64
	// The stream runs, and what reads the sessions to be told when they change, by the number each was given
	started  bool
	watchers map[int]func() tea.Cmd
	watched  int
}

func newRegistry(d *desk) *registry {
	return &registry{desk: d, live: map[string]*agentv1.LiveSession{}, watchers: map[int]func() tea.Cmd{}}
}

// Follows the Ongoing stream for the life of the app, opening it again after a pause while it fails. Nothing of it waits on the UI loop
func (r *registry) follow() tea.Cmd {
	if r.started {
		return nil
	}
	r.started = true
	kit, agents := r.desk.kit, r.desk.agents
	go func() {
		ctx := kit.Env.Ctx
		pause := ongoingPause
		for ctx.Err() == nil {
			if stream, err := agents.Ongoing(ctx, &agentv1.OngoingRequest{}); err == nil {
				for {
					response, err := stream.Receive()
					if err != nil {
						break
					}
					pause = ongoingPause
					listed := response.GetSessions()
					kit.ApplyBehind(func() tea.Cmd { return r.take(listed) })
				}
				stream.Close()
			}
			// The registry keeps the last list it was sent until the stream answers again with the whole list
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, ongoingPauseMost)
		}
	}()
	return nil
}

// Takes in the sessions the server runs now, and tells what reads them
func (r *registry) take(listed []*agentv1.LiveSession) tea.Cmd {
	before := r.live
	r.live = make(map[string]*agentv1.LiveSession, len(listed))
	r.order = r.order[:0]
	for _, s := range listed {
		r.live[s.GetSessionId()] = s
		r.order = append(r.order, s.GetSessionId())
	}
	r.version++
	cmds := []tea.Cmd{r.desk.heard(before)}
	for _, tell := range r.watchers {
		cmds = append(cmds, tell())
	}
	// The bar and the windows that draw subagents are drawn again only when something they show changed, not for what a session is doing
	// word by word
	if !barChanged(before, r.live) {
		return tea.Batch(cmds...)
	}
	for _, c := range r.desk.chats {
		if len(c.spawn.agents) > 0 || len(r.subagentsOf(c)) > 0 || c.tree != nil {
			cmds = append(cmds, c.kit.WM.Touch(c))
		}
	}
	r.desk.restatus()
	return tea.Batch(cmds...)
}

// Whether the sessions differ in anything the bar or the subagents of a window show: which sessions there are, and of each its title,
// task, marks, holder and place among its family
func barChanged(before, now map[string]*agentv1.LiveSession) bool {
	if len(before) != len(now) {
		return true
	}
	for id, s := range now {
		was := before[id]
		if was == nil || was.GetTitle() != s.GetTitle() || was.GetGoal() != s.GetGoal() || was.GetBusy() != s.GetBusy() ||
			was.GetWaiting() != s.GetWaiting() || was.GetFailed() != s.GetFailed() || was.GetMine() != s.GetMine() ||
			was.GetHolder() != s.GetHolder() || was.GetParentId() != s.GetParentId() || was.GetRelation() != s.GetRelation() ||
			was.GetConversationId() != s.GetConversationId() || was.GetSubagentId() != s.GetSubagentId() {
			return true
		}
	}
	return false
}

// Has tell run each time the sessions change, until the returned function is called
func (r *registry) watch(tell func() tea.Cmd) func() {
	r.watched++
	at := r.watched
	r.watchers[at] = tell
	return func() { delete(r.watchers, at) }
}

// The session by id as the server last said, nil when it does not run it
func (r *registry) of(id string) *agentv1.LiveSession { return r.live[id] }

// The session the server runs whose conversation or id is the one given, nil for none
func (r *registry) conversation(id string) *agentv1.LiveSession {
	if s := r.live[id]; s != nil {
		return s
	}
	for _, key := range r.order {
		if s := r.live[key]; s.GetConversationId() == id {
			return s
		}
	}
	return nil
}

// Sessions this terminal runs that no window here shows, subagents left to their parents, in the order the server listed them
func (r *registry) unshown() []*agentv1.LiveSession {
	var out []*agentv1.LiveSession
	for _, id := range r.order {
		s := r.live[id]
		if r.desk.ours(s) && s.GetRelation() != relationSubagent && r.desk.showing(cmp.Or(s.GetConversationId(), id)) == nil &&
			r.desk.showing(id) == nil {
			out = append(out, s)
		}
	}
	return out
}

// The first session this terminal runs that no window shows and that waits for the user, nil for none
func (r *registry) waiting() *agentv1.LiveSession {
	for _, s := range r.unshown() {
		if s.GetWaiting() {
			return s
		}
	}
	return nil
}

// Subagent sessions the server runs under the window's session, those of its subagents too, each after the session it came from
func (r *registry) subagentsOf(c *chat) []*agentv1.LiveSession {
	if c.id == "" {
		return nil
	}
	under := map[string]bool{c.id: true, c.conversation: true}
	var out []*agentv1.LiveSession
	for grew := true; grew; {
		grew = false
		for _, id := range r.order {
			if s := r.live[id]; s.GetRelation() == relationSubagent && !under[id] && under[s.GetParentId()] {
				under[id], grew = true, true
				out = append(out, s)
			}
		}
	}
	return out
}

// Whether the session belongs to this terminal: this terminal holds it, its own server holds it, or a window here shows it and may write it
func (d *desk) ours(s *agentv1.LiveSession) bool {
	switch {
	case !s.GetMine():
		return false
	case s.GetHolder() != "" || d.kit.OwnServer():
		return true
	}
	return d.showing(s.GetSessionId()) != nil || d.showing(s.GetConversationId()) != nil
}

// Name a session goes by in a line: its title, otherwise what it is
func sessionName(s *agentv1.LiveSession) string {
	if title := strs.Line(s.GetTitle()); title != "" {
		return title
	}
	return "A session"
}

// Tells the user what changed in the sessions this terminal runs that no window shows: one that began to wait for them, one whose reply
// ended or failed
func (d *desk) heard(before map[string]*agentv1.LiveSession) tea.Cmd {
	// A reply that finished well while no window in front showed its session reads as not looked at yet until a window shows it
	for id, s := range d.registry.live {
		was := before[id]
		switch {
		case s.GetBusy() || !d.ours(s):
			delete(d.fresh, id)
		case was.GetBusy() && !s.GetFailed() && !d.fronts(s):
			d.fresh[id] = true
		}
	}
	for id := range d.fresh {
		if d.registry.live[id] == nil {
			delete(d.fresh, id)
		}
	}
	var cmds []tea.Cmd
	for _, s := range d.registry.unshown() {
		was := before[s.GetSessionId()]
		if was == nil {
			continue
		}
		name := sessionName(s)
		switch {
		case s.GetWaiting() && !was.GetWaiting():
			cmds = append(cmds, d.kit.WM.Toast(name+" is waiting for you.", wm.Warn, wm.DefaultToastTTL))
		case was.GetBusy() && !s.GetBusy() && s.GetFailed():
			cmds = append(cmds, d.kit.WM.Toast(name+" failed.", wm.Error, wm.DefaultToastTTL))
		case was.GetBusy() && !s.GetBusy():
			cmds = append(cmds, d.kit.WM.Toast(name+" finished its reply.", wm.Info, wm.DefaultToastTTL))
		}
	}
	return tea.Batch(cmds...)
}

// The sessions of this terminal on the bar: one entry per session that is not started under another, by order of start, each family in
// its colour with the sessions under it as marks after it. And in the field, the first session no window shows that waits for the user
func (d *desk) entries(status *wm.Status) {
	roots, under := d.registry.families()
	for i, s := range roots {
		e := wm.Entry{Key: s.GetSessionId(), Title: d.entryTitle(s), Signal: d.signalOf(s), Front: d.fronts(s), Family: i}
		for _, child := range under[s.GetSessionId()] {
			e.Children = append(e.Children, wm.Child{Key: child.GetSessionId(), Signal: d.signalOf(child)})
		}
		status.Sessions = append(status.Sessions, e)
	}
	status.Open, status.More = d.openEntry, "open."+ongoingScreen
	var first *agentv1.LiveSession
	waiting := 0
	for _, s := range d.registry.unshown() {
		if s.GetWaiting() {
			waiting++
			if first == nil {
				first = s
			}
		}
	}
	if first != nil && status.Notice.Text == "" {
		status.Notice = wm.Notice{Text: sessionName(first) + ": waiting for you", Signal: wm.Blocked, More: waiting - 1,
			Action: "open." + waitingScreen}
	}
}

// Relations of a session started under another, which follows that session on the bar and in the tree
var childRelations = []string{relationSubagent, "spawned", "fork", "branch"}

// Sessions of this terminal in families: the sessions started under none of them by order of start, and under each the sessions started
// under it or under those, in the order the server lists them
func (r *registry) families() ([]*agentv1.LiveSession, map[string][]*agentv1.LiveSession) {
	held := map[string]*agentv1.LiveSession{}
	for _, id := range r.order {
		if s := r.live[id]; r.desk.ours(s) {
			held[id] = s
		}
	}
	rootOf := func(s *agentv1.LiveSession) string {
		id := s.GetSessionId()
		for range len(held) {
			parent := held[s.GetParentId()]
			if parent == nil || !slices.Contains(childRelations, s.GetRelation()) {
				break
			}
			s, id = parent, parent.GetSessionId()
		}
		return id
	}
	var roots []*agentv1.LiveSession
	under := map[string][]*agentv1.LiveSession{}
	for _, id := range r.order {
		s := held[id]
		if s == nil {
			continue
		}
		if root := rootOf(s); root == id {
			roots = append(roots, s)
		} else {
			under[root] = append(under[root], s)
		}
	}
	slices.SortStableFunc(roots, func(a, b *agentv1.LiveSession) int { return a.GetStarted().AsTime().Compare(b.GetStarted().AsTime()) })
	return roots, under
}

// Mark of a session on the bar: waiting for the user, working, its last reply failed, a reply finished that nobody looked at, or idle
func (d *desk) signalOf(s *agentv1.LiveSession) wm.Signal {
	id := s.GetSessionId()
	switch {
	case s.GetWaiting():
		return wm.Blocked
	case s.GetBusy():
		return wm.Working
	case s.GetFailed():
		return wm.Failed
	case d.fresh[id]:
		return wm.Fresh
	}
	if c := d.showing(id); c != nil && c.unseen {
		return wm.Fresh
	}
	return wm.Idle
}

// entryTitle returns the bar's name for a session: its title, its window's title, or its id's start.
func (d *desk) entryTitle(s *agentv1.LiveSession) string {
	if title := strs.Line(s.GetTitle()); title != "" {
		return title
	}
	if c := d.showing(s.GetSessionId()); c != nil && c.Title() != "" {
		return c.Title()
	}
	return strs.Head(s.GetSessionId(), 8)
}

// Whether the session is the one of the window in front
func (d *desk) fronts(s *agentv1.LiveSession) bool {
	c := d.front
	return c != nil && (c.id == s.GetSessionId() || c.conversation != "" && c.conversation == s.GetConversationId())
}

// One row of the tree of this terminal's sessions: the session and how deep under its family's first session it sits
type ongoingRow struct {
	s     *agentv1.LiveSession
	depth int
}

// The sessions of this terminal as a tree, each family after the one before it, a session under the one it was started under. The rows
// follow what the server runs while the list shows, and enter opens the session in a window
func (d *desk) ongoing() tea.Cmd {
	kit := d.kit
	t := kit.Env.Theme
	var rows []ongoingRow
	var version uint64
	made := func() {
		if version == d.registry.version && rows != nil {
			return
		}
		version, rows = d.registry.version, []ongoingRow{}
		roots, under := d.registry.families()
		for _, root := range roots {
			rows = append(rows, ongoingRow{s: root})
			depth := map[string]int{root.GetSessionId(): 0}
			for _, s := range under[root.GetSessionId()] {
				depth[s.GetSessionId()] = depth[s.GetParentId()] + 1
				rows = append(rows, ongoingRow{s: s, depth: depth[s.GetSessionId()]})
			}
		}
	}
	var hub *cards.Hub
	list := cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Sessions in this terminal",
		Glyph:   t.Glyphs.Sessions,
		Key:     ongoingScreen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: []render.Column{{Flex: 1}, {}},
		Rows: func() [][]string {
			made()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = []string{strings.Repeat(" ", space.Lead*r.depth) + d.entryTitle(r.s), render.Dim(ongoingWords(d.signalOf(r.s)), t)}
			}
			return cells
		},
		Empty: func() string { return "This terminal has no running sessions." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) {
					return nil
				}
				return tea.Batch(kit.WM.DismissCard(hub), d.openEntry(rows[i].s.GetSessionId()))
			},
		},
	})
	hub = kit.Hub(ongoingScreen, list)
	unwatch := d.registry.watch(func() tea.Cmd {
		list.Refresh()
		return kit.WM.Touch(hub)
	})
	hub.OnClose(func() tea.Cmd {
		unwatch()
		return nil
	})
	return kit.WM.ShowOverlay(hub)
}

// What a session of the tree does, in a word or two
func ongoingWords(s wm.Signal) string {
	switch s {
	case wm.Blocked:
		return "waiting for you"
	case wm.Working:
		return "working"
	case wm.Failed:
		return "failed"
	case wm.Fresh:
		return "finished"
	}
	return ""
}

// Opens the session of an entry of the bar, or goes to the window that shows it
func (d *desk) openEntry(key string) tea.Cmd {
	if d.fresh[key] {
		delete(d.fresh, key)
		d.restatus()
	}
	return d.openSession(d.registry.of(key).GetProfile(), key)
}

// Asks the server what it has to tell the user, such as a session database it set aside, on the terminal's profile and on each other
// profile a window here shows a session of, and shows each once
func (d *desk) hear() tea.Cmd {
	profiles := []string{""}
	for _, c := range d.chats {
		if on := c.on(); !slices.Contains(profiles, on) {
			profiles = append(profiles, on)
		}
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		var notices []string
		for _, name := range profiles {
			if response, err := d.sessions.Notices(ctx, &sessionsv1.NoticesRequest{Profile: name}); err == nil {
				notices = append(notices, response.GetNotices()...)
			}
		}
		if len(notices) == 0 {
			return nil
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			for _, text := range notices {
				cmds = append(cmds, wm.Notify(text, wm.Warn))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Follows whether this terminal keeps a breadcrumb of the session in front, to continue it there
func (d *desk) follow(_ *tui.Kit, value string) tea.Cmd {
	// A toggle written as ${NAME} comes as the text its variable holds, which reads as on or off as the server reads it. On for none
	var held any
	d.crumbs = yaml.Unmarshal([]byte(value), &held) != nil || held == nil || app.On(value)
	return nil
}

// Writes this terminal's breadcrumb to the session of the window in front, when breadcrumbs are kept: only the window in front writes it,
// so it names the session this terminal shows
func (d *desk) remember(c *chat) tea.Cmd {
	id, directory := c.id, cmp.Or(c.folder, d.kit.Env.WorkDir())
	if !d.crumbs || id == "" || c != d.front {
		return nil
	}
	return tui.Behind(func() func() tea.Cmd {
		// Breadcrumbs are kept by terminal, so they live in icebath's own folder rather than a profile's
		if root, _, err := profile.Home(); err == nil {
			sessions.Remember(root, id, directory)
		}
		return nil
	})
}

// Words for who runs a session a window here may not write: another process by its purpose, computer and process id, another terminal of
// the server that answers, or that server
func runBy(owner *sessionsv1.Owner, holder, host string) string {
	pid := ""
	if owner.GetPid() > 0 {
		pid = " (pid " + strconv.Itoa(int(owner.GetPid())) + ")"
	}
	where := ""
	if h := owner.GetHost(); h != "" && h != host {
		where = " on " + h
	}
	switch {
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "server":
		return "The server" + where + pid + " runs this session."
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "command":
		return "A command" + where + pid + " runs this session."
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "window":
		return "Another terminal" + where + pid + " runs this session."
	case owner.GetProcess() != "" && !owner.GetHere():
		return "Another icebath" + where + pid + " runs this session."
	case holder != "":
		return "Another terminal on this server runs this session."
	}
	return "The server runs this session."
}

// Few words for who runs a session a window here may not write, as a list's state column says it
func runner(owner *sessionsv1.Owner, holder string) string {
	switch {
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "server":
		return "run by a server"
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "command":
		return "run by a command"
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "window":
		return "in another terminal"
	case owner.GetProcess() != "" && !owner.GetHere():
		return "in another icebath"
	case holder != "":
		return "in another terminal"
	}
	return "run by the server"
}

// Name of this computer, which tells a process here from one on another computer
func hostName() string {
	host, _ := os.Hostname()
	return host
}
