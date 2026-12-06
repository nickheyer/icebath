package app

import (
	"cmp"
	"context"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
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

// ongoingPause is the wait before the Ongoing stream is opened again after it ended, doubled each time it fails up to ongoingPauseMost.
// The bar keeps every entry meanwhile.
const (
	ongoingPause     = time.Second
	ongoingPauseMost = 30 * time.Second
)

// relationSubagent is the relation that marks a subagent's session.
const relationSubagent = "subagent"

// registry has the server's running sessions from its Ongoing stream. The bar, this terminal's session list and the subagent views read
// it together with the windows here (desk.mine), so a window's session keeps its entry while the server's list is read again, after a read
// failed, after the stream ended and after the server released the session's run.
type registry struct {
	desk *desk
	// live has the sessions by id, and order has their ids in the server's order.
	live  map[string]*agentv1.LiveSession
	order []string
	// version moves whenever the sessions change, and every cached drawing that shows them is keyed by it.
	version uint64
	// started is true once the stream runs. watchers has the callbacks that hear about every change, by their numbers.
	started  bool
	watchers map[int]func() tea.Cmd
	watched  int
	// previews has, by id, the first message read off the UI loop for each listed session without a title or a window here, and an empty
	// text for a session read before its first message. reading has the ids being read.
	previews map[string]string
	reading  map[string]bool
	// cancel ends the stream open now, and hurry has the stream opened again without a pause (again). Both are guarded by mu, because the
	// stream runs off the UI loop.
	mu     sync.Mutex
	cancel context.CancelFunc
	hurry  bool
}

// again has the Ongoing stream opened again at once, such as after the computer woke from sleep, when a stream that was open across the
// sleep may wait for minutes on a connection that the sleep broke.
func (r *registry) again() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hurry = true
	if r.cancel != nil {
		r.cancel()
	}
}

func newRegistry(d *desk) *registry {
	return &registry{desk: d, live: map[string]*agentv1.LiveSession{}, watchers: map[int]func() tea.Cmd{}, previews: map[string]string{},
		reading: map[string]bool{}}
}

// follow follows the Ongoing stream while the app runs, and opens it again after a pause while it fails. The registry keeps the server's
// last list until the stream answers again with a full list, so a failed read or an ended stream does not remove any entry. Its reads
// never wait on the UI loop.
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
			reading, cancel := context.WithCancel(ctx)
			r.mu.Lock()
			r.cancel = cancel
			r.mu.Unlock()
			if stream, err := agents.Ongoing(reading, &agentv1.OngoingRequest{}); err == nil {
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
			cancel()
			if ctx.Err() != nil {
				return
			}
			// A stream ended for a wake is opened again at once
			r.mu.Lock()
			hurry := r.hurry
			r.hurry = false
			r.mu.Unlock()
			if hurry {
				pause = ongoingPause
				continue
			}
			// A computer that wakes from sleep opens the stream again at once, from the first pause on
			if waitAwake(ctx, pause, time.Second) {
				pause = ongoingPause
				continue
			}
			pause = min(2*pause, ongoingPauseMost)
		}
	}()
	return nil
}

// wakeEvery is how often the app checks off the UI loop whether the computer woke from sleep (watchWakes).
const wakeEvery = 5 * time.Second

// watchWakes notices off the UI loop, for the app's life, each time the computer wakes from sleep, and then has every window's stream
// and the Ongoing stream opened again at once (awake). A stream that was open across a sleep may otherwise wait for minutes on a
// connection that the sleep broke, while the session moved on. So the current details show again within seconds of a wake (I3).
func (d *desk) watchWakes() tea.Cmd {
	kit := d.kit
	go func() {
		ctx := kit.Env.Ctx
		for ctx.Err() == nil {
			if waitAwake(ctx, time.Duration(math.MaxInt64), wakeEvery) {
				kit.Apply(d.awake)
			}
		}
	}()
	return nil
}

// awake opens every window's stream and the Ongoing stream again after the computer woke from sleep. The windows keep every detail on
// screen while their streams open (dropped), and each window's next opening reports its session's current state (chat.opened).
func (d *desk) awake() tea.Cmd {
	d.registry.again()
	var cmds []tea.Cmd
	for _, c := range d.chats {
		if c.id != "" && c.stop != nil {
			c.redials = 0
			cmds = append(cmds, c.watch(reconnectWords))
		}
	}
	return tea.Batch(cmds...)
}

// take takes in the server's current sessions and tells every watcher. It reads each listed session's first message where the session's
// name needs it (preview).
func (r *registry) take(listed []*agentv1.LiveSession) tea.Cmd {
	before := r.live
	r.live = make(map[string]*agentv1.LiveSession, len(listed))
	r.order = r.order[:0]
	for _, s := range listed {
		r.live[s.GetSessionId()] = s
		r.order = append(r.order, s.GetSessionId())
	}
	r.version++
	// Each session that belongs to this terminal now is remembered as this terminal's (ours), including descendant subagents/forks/spawns.
	for grew := true; grew; {
		grew = false
		for id, s := range r.live {
			if !r.desk.owned[id] && (r.desk.ours(s) || r.desk.spawnedHere(s)) {
				r.desk.owned[id] = true
				grew = true
			}
		}
	}
	for id, s := range r.live {
		if r.desk.owned[id] && s.GetRelation() != relationSubagent {
			r.desk.kept[id] = s
		}
	}
	cmds := []tea.Cmd{r.desk.heard(before), r.preview(before)}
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
			cmds = append(cmds, c.kit.WM.Touch(c), c.ticking())
		}
	}
	r.desk.restatus()
	return tea.Batch(cmds...)
}

// preview reads off the UI loop each listed session's first message where the session takes its name from that message: a session
// without a title, a goal or a window here. A session read before its first message is read again when its reply starts or ends, because
// a message has come by then. One call reads the sessions on one profile.
func (r *registry) preview(before map[string]*agentv1.LiveSession) tea.Cmd {
	d := r.desk
	asked := map[string][]string{}
	for _, id := range r.order {
		s := r.live[id]
		first, read := r.previews[id]
		switch {
		case r.reading[id] || s.GetTitle() != "" || s.GetRelation() == relationSubagent && s.GetGoal() != "":
		case d.showing(id) != nil || d.showing(s.GetConversationId()) != nil:
		case !read || first == "" && (before[id] == nil || before[id].GetBusy() != s.GetBusy()):
			r.reading[id] = true
			asked[s.GetProfile()] = append(asked[s.GetProfile()], id)
		}
	}
	// Previews for sessions that left the server's list are dropped, so the map keeps only listed sessions
	for id := range r.previews {
		if r.live[id] == nil {
			delete(r.previews, id)
		}
	}
	if len(asked) == 0 {
		return nil
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		read := map[string]string{}
		var failed []string
		for profile, ids := range asked {
			response, err := d.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: ids, Profile: profile, Limit: int32(len(ids)),
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true}})
			if err != nil {
				failed = append(failed, ids...)
				continue
			}
			for _, id := range ids {
				read[id] = ""
			}
			for _, session := range response.GetSessions() {
				read[session.GetId()] = session.GetPreview()
			}
		}
		return func() tea.Cmd {
			// A read that failed is asked again with the next list, and the session keeps its plain name until then
			for _, id := range failed {
				delete(r.reading, id)
			}
			changed := false
			for id, first := range read {
				delete(r.reading, id)
				if r.live[id] == nil {
					continue
				}
				changed = changed || r.previews[id] != first
				r.previews[id] = first
			}
			if !changed {
				return nil
			}
			r.version++
			d.restatus()
			cmds := make([]tea.Cmd, 0, len(r.watchers))
			for _, tell := range r.watchers {
				cmds = append(cmds, tell())
			}
			return tea.Batch(cmds...)
		}
	})
}

// barChanged reports whether the two lists differ in anything that the bar or a window's subagents show: which sessions are listed, and
// each session's title, task, marks, holder and place in its family.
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

// of returns the session with the id from the server's last list. It returns nil when the server does not run the session.
func (r *registry) of(id string) *agentv1.LiveSession { return r.live[id] }

// conversation returns the listed session with the id given, or with the id given as its conversation. It returns nil when no listed
// session matches.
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

// unshown returns this terminal's listed sessions that no window here shows, in the server's order. Subagent sessions are left to their
// parents.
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

// waiting returns this terminal's first session that no window shows and that waits for the user. It returns nil when no session waits.
func (r *registry) waiting() *agentv1.LiveSession {
	for _, s := range r.unshown() {
		if s.GetWaiting() {
			return s
		}
	}
	return nil
}

// subagentsOf returns the listed subagent sessions under the window's session, including the subagents' own subagents, each after its
// parent.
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

// ours reports whether the session belongs to this terminal (writable here, or spawned under one of this terminal's sessions).
// Read-only foreign sessions viewed here are never claimed as ours.
func (d *desk) ours(s *agentv1.LiveSession) bool {
	if s == nil {
		return false
	}
	id := s.GetSessionId()
	if c := d.showing(id); c != nil && !c.readOnly() {
		return true
	}
	if conv := s.GetConversationId(); conv != "" {
		if c := d.showing(conv); c != nil && !c.readOnly() {
			return true
		}
	}
	if !s.GetMine() && !d.owned[id] {
		return false
	}
	return s.GetHolder() != "" || d.kit.OwnServer() || d.owned[id]
}

// spawnedHere reports whether s is a child/subagent/fork/spawned session descended from a session owned by this terminal.
func (d *desk) spawnedHere(s *agentv1.LiveSession) bool {
	if s == nil {
		return false
	}
	pid := s.GetParentId()
	for range len(d.registry.live) + len(d.kept) + 1 {
		if pid == "" {
			return false
		}
		if d.owned[pid] || d.kept[pid] != nil {
			return true
		}
		if c := d.showing(pid); c != nil && !c.readOnly() {
			return true
		}
		parent := d.registry.live[pid]
		if parent == nil {
			return false
		}
		if d.ours(parent) {
			return true
		}
		pid = parent.GetParentId()
	}
	return false
}

// mine returns this terminal's ongoing sessions: listed sessions belonging to this terminal, writable open chat windows, and
// non-subagent sessions switched away from in shared windows so every session of this terminal stays reachable on the hotbar.
func (d *desk) mine() []*agentv1.LiveSession {
	var out []*agentv1.LiveSession
	seen := map[string]bool{}
	add := func(s *agentv1.LiveSession) {
		if s == nil || seen[s.GetSessionId()] {
			return
		}
		seen[s.GetSessionId()] = true
		if conv := s.GetConversationId(); conv != "" {
			seen[conv] = true
		}
		out = append(out, s)
	}
	for _, id := range d.registry.order {
		if s := d.registry.live[id]; d.ours(s) || d.spawnedHere(s) {
			add(s)
		}
	}
	for _, c := range d.chats {
		if c.id == "" || c.readOnly() || seen[c.id] || (c.conversation != "" && seen[c.conversation]) {
			continue
		}
		add(c.live())
	}
	var keptIDs []string
	for id := range d.kept {
		if !seen[id] {
			keptIDs = append(keptIDs, id)
		}
	}
	slices.Sort(keptIDs)
	for _, id := range keptIDs {
		k := d.kept[id]
		if k != nil && !seen[k.GetConversationId()] {
			add(k)
		}
	}
	return out
}

// sessionsVersion moves whenever the server's list, the windows here or the bar's status changes. Cached rows for this terminal's sessions
// are keyed by it.
func (d *desk) sessionsVersion() uint64 { return d.registry.version + uint64(d.windows) + d.restated }

// nameWidth is the column limit for a name made from a first message's words.
const nameWidth = 40

// sessionTitle returns what this terminal calls a session everywhere: on the bar, in this terminal's session list, on its
// window, in a toast and on the terminal's tab. It is the title that the model or the user gave the session, otherwise its first
// message's first words, whole words only, otherwise its plain name "Session N", where N numbers it among this terminal's windows and
// stays the same while its window is open. No place shows a session id instead.
func sessionTitle(title, first string, number int) string {
	if title = strs.Line(title); title != "" {
		return title
	}
	if words := firstWords(first, nameWidth); words != "" {
		return words
	}
	return "Session " + strconv.Itoa(number)
}

// firstWords returns the text's first words on one line within width columns, each word whole. The first word shows whole even where it
// is wider than the columns, because a word is never cut.
func firstWords(text string, width int) string {
	var out strings.Builder
	used := 0
	for _, word := range strings.Fields(text) {
		w := ansi.StringWidth(word)
		if used > 0 && used+1+w > width {
			break
		}
		if used > 0 {
			out.WriteByte(' ')
			used++
		}
		out.WriteString(word)
		used += w
	}
	return out.String()
}

// numberOf returns the number in the plain name for a session that no window here shows. The number comes from the window counter the
// first time the session needs it, so it stays the same while the terminal runs and never repeats another window's number.
func (d *desk) numberOf(id string) int {
	if n, ok := d.numbers[id]; ok {
		return n
	}
	d.opened++
	d.numbers[id] = d.opened
	return d.opened
}

// nameOf returns the name for a session that the server lists or a window here shows. A window's session takes the window's name
// (chat.nameWith), with the server's title while the window has not heard one. Any other session takes the one name (sessionTitle) from
// its title, from a subagent's goal or from the first message read for the bar (registry.preview), and otherwise its plain name.
func (d *desk) nameOf(s *agentv1.LiveSession) string {
	id := s.GetSessionId()
	c := d.showing(id)
	if c == nil {
		c = d.showing(s.GetConversationId())
	}
	if c != nil {
		return c.nameWith(s.GetTitle())
	}
	first := d.registry.previews[id]
	if s.GetRelation() == relationSubagent {
		first = cmp.Or(strs.Line(s.GetGoal()), first)
	}
	return sessionTitle(s.GetTitle(), first, d.numberOf(id))
}

// heard tells the user about changes to this terminal's sessions that no window shows: a session that started waiting for them, and a
// reply that ended or failed. Each session is named by nameOf.
func (d *desk) heard(before map[string]*agentv1.LiveSession) tea.Cmd {
	// A reply that finished well while no focused window showed its session reads as unseen until a window shows it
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
		name := d.nameOf(s)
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

// entries puts this terminal's sessions on the bar (desk.mine): one entry per session that is not started under another, by order of start,
// each family in its colour with the sessions under it as marks after it, and in the field the first session that no window shows and
// that waits for the user. Every entry is named by nameOf, never by an id.
func (d *desk) entries(status *wm.Status) {
	roots, under := d.families()
	for i, s := range roots {
		e := wm.Entry{Key: s.GetSessionId(), Title: d.nameOf(s), Signal: d.signalOf(s), Front: d.fronts(s), Family: i}
		for _, child := range under[s.GetSessionId()] {
			e.Children = append(e.Children, wm.Child{Key: child.GetSessionId(), Title: d.nameOf(child),
				Relation: child.GetRelation(), Signal: d.signalOf(child), Front: d.fronts(child)})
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
		status.Notice = wm.Notice{Text: d.nameOf(first) + ": waiting for you", Signal: wm.Blocked, More: waiting - 1,
			Action: "open." + waitingScreen}
	}
}

// childRelations lists the relations that place a session under its parent on the bar and in the tree.
var childRelations = []string{relationSubagent, "spawned", "fork", "branch"}

// families returns this terminal's sessions (desk.mine) in families: the sessions started under none of them by order of start, and under
// each the sessions started under it or under those, in the order the server lists them.
func (d *desk) families() ([]*agentv1.LiveSession, map[string][]*agentv1.LiveSession) {
	listed := d.mine()
	held := make(map[string]*agentv1.LiveSession, len(listed))
	for _, s := range listed {
		held[s.GetSessionId()] = s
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
	for _, s := range listed {
		if root := rootOf(s); root == s.GetSessionId() {
			roots = append(roots, s)
		} else {
			under[root] = append(under[root], s)
		}
	}
	slices.SortStableFunc(roots, func(a, b *agentv1.LiveSession) int { return d.startOf(a).Compare(d.startOf(b)) })
	return roots, under
}

// startOf returns when the session's conversation started: from the server's list, otherwise from the window that shows it, otherwise
// when that window took the session up. It returns the zero time when neither knows the start.
func (d *desk) startOf(s *agentv1.LiveSession) time.Time {
	if at, known := knownTime(s.GetStarted()); known {
		return at
	}
	if c := d.showing(s.GetSessionId()); c != nil {
		if at, known := knownTime(c.log.state.GetStarted()); known {
			return at
		}
		return c.tookUp
	}
	return time.Time{}
}

// signalOf returns a session's mark on the bar: waiting for the user, working, failed on its last reply, finished with a reply that the
// user has not seen, or idle. A window that shows the session hears every event on the session's own stream immediately, so the window's
// state comes before the server's list, which is read again only from time to time and keeps its last reading while it can't be read.
func (d *desk) signalOf(s *agentv1.LiveSession) wm.Signal {
	id := s.GetSessionId()
	waiting, busy, failed := s.GetWaiting(), s.GetBusy(), s.GetFailed()
	c := d.showing(id)
	if c != nil {
		waiting, busy = len(c.log.approvals) > 0 || c.log.questions != nil, c.log.busy
		failed = !busy && (failed || c.failedLast())
	}
	switch {
	case waiting:
		return wm.Blocked
	case busy:
		return wm.Working
	case failed:
		return wm.Failed
	case d.fresh[id], c != nil && c.unseen:
		return wm.Fresh
	}
	return wm.Idle
}

// fronts reports whether the session is the focused window's session.
func (d *desk) fronts(s *agentv1.LiveSession) bool {
	c := d.front
	return c != nil && (c.id == s.GetSessionId() || c.conversation != "" && c.conversation == s.GetConversationId())
}

// ongoingRow is one row in this terminal's session tree: the session and its depth under its family's first session.
type ongoingRow struct {
	s     *agentv1.LiveSession
	depth int
}

// ongoing lists this terminal's sessions (desk.families) as a tree: each family after the previous family, and each session under its
// parent. The rows follow the server's list and the windows while the list shows, each row named by nameOf, and enter opens the selected
// session in a window.
func (d *desk) ongoing() tea.Cmd {
	kit := d.kit
	t := kit.Env.Theme
	var rows []ongoingRow
	var version uint64
	made := func() {
		if version == d.sessionsVersion() && rows != nil {
			return
		}
		version, rows = d.sessionsVersion(), []ongoingRow{}
		roots, under := d.families()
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
				cells[i] = []string{strings.Repeat(" ", space.Lead*r.depth) + d.nameOf(r.s), render.Dim(ongoingWords(d.signalOf(r.s)), t)}
			}
			return cells
		},
		Empty: func() string { return "No running sessions yet." },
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

// ongoingWords returns a session's state in the tree in a word or two.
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

// openEntry focuses the window that shows a bar entry's session, or opens the session in the shared window.
func (d *desk) openEntry(key string) tea.Cmd {
	if d.fresh[key] {
		delete(d.fresh, key)
		d.restatus()
	}
	prof := d.registry.of(key).GetProfile()
	if prof == "" {
		if c := d.showing(key); c != nil {
			prof = c.on()
		} else if k := d.kept[key]; k != nil {
			prof = k.GetProfile()
		}
	}
	return d.openSession(prof, key)
}

// hear asks the server for its notices to the user, such as a session database it moved to a backup, on the terminal's profile and on
// each other profile with a session in a window here, and shows each notice once.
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

// follow follows whether this terminal keeps a breadcrumb for the focused session, so the session can continue here later.
func (d *desk) follow(_ *tui.Kit, value string) tea.Cmd {
	// A toggle written as ${NAME} arrives as its variable's value, which is on or off by the server's reading. An empty value means on
	var held any
	d.crumbs = yaml.Unmarshal([]byte(value), &held) != nil || held == nil || app.On(value)
	return nil
}

// remember writes this terminal's breadcrumb for the focused window's session while breadcrumbs are kept. Only the focused window writes
// it, so the breadcrumb points at the session that this terminal shows.
func (d *desk) remember(c *chat) tea.Cmd {
	id, directory := c.id, cmp.Or(c.folder, d.kit.Env.WorkDir())
	if !d.crumbs || id == "" || c != d.front {
		return nil
	}
	return tui.Behind(func() func() tea.Cmd {
		// Breadcrumbs are kept for each terminal, so they live in icebath's own folder rather than in a profile's folder
		if root, _, err := profile.Home(); err == nil {
			sessions.Remember(root, id, directory)
		}
		return nil
	})
}

// runBy returns a sentence about who runs a session that a window here may not write: another process with its purpose, computer and
// process id, another terminal on the same server, or the server itself.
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

// runner returns a few words about who runs a session that a window here may not write, for a list's state column.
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
