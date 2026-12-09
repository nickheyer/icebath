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
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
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

// convKey returns the stable conversation identifier for a live session, falling back to its session id.
func convKey(s *agentv1.LiveSession) string {
	if s == nil {
		return ""
	}
	return cmp.Or(s.GetConversationId(), s.GetSessionId())
}

// forget removes session/conversation ids from hotbar ownership, kept snapshots, hidden flags, and fresh markers.
func (d *desk) forget(ids ...string) {
	drop := map[string]bool{}
	for _, id := range ids {
		if id == "" {
			continue
		}
		drop[id] = true
		delete(d.kept, id)
		delete(d.owned, id)
		delete(d.hidden, id)
		delete(d.fresh, id)
	}
	if len(drop) == 0 {
		return
	}
	for id, snap := range d.kept {
		if snap != nil && drop[snap.GetConversationId()] {
			delete(d.kept, id)
			delete(d.owned, id)
			delete(d.hidden, id)
			delete(d.fresh, id)
		}
	}
}

// isEnding reports whether a session is currently being ended by /clear while the async End RPC settles.
func (d *desk) isEnding(s *agentv1.LiveSession) bool {
	if s == nil {
		return false
	}
	if d.ending[s.GetSessionId()] {
		return true
	}
	conv := s.GetConversationId()
	return conv != "" && d.ending[conv]
}

// isHidden reports whether the user explicitly hid this session (or its conversation) from the top bar.
func (d *desk) isHidden(s *agentv1.LiveSession) bool {
	if s == nil {
		return false
	}
	if d.hidden[s.GetSessionId()] {
		return true
	}
	conv := s.GetConversationId()
	return conv != "" && d.hidden[conv]
}

// unhide removes any of the given session/conversation ids from the hidden set and reports whether anything changed.
func (d *desk) unhide(ids ...string) bool {
	changed := false
	for _, id := range ids {
		if id != "" && d.hidden[id] {
			delete(d.hidden, id)
			changed = true
		}
	}
	return changed
}

// familyOf returns a stable monotonic family color index for a root session's conversation so closing one root never shifts other
// families' colors.
func (d *desk) familyOf(root *agentv1.LiveSession) int {
	key := convKey(root)
	if key == "" {
		return 0
	}
	if d.familyID == nil {
		d.familyID = map[string]int{}
	}
	if id, ok := d.familyID[key]; ok {
		return id
	}
	id := d.nextFamily
	d.nextFamily++
	d.familyID[key] = id
	return id
}

func (d *desk) migrateFamily(from, to string) {
	if from == "" || to == "" || from == to || d.familyID == nil {
		return
	}
	if id, ok := d.familyID[from]; ok {
		if _, exists := d.familyID[to]; !exists {
			d.familyID[to] = id
		}
		delete(d.familyID, from)
	}
}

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
			// When the computer wakes from sleep, the stream opens again at once and the pause resets to ongoingPause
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
	d := r.desk
	before := r.live
	r.live = make(map[string]*agentv1.LiveSession, len(listed))
	r.order = r.order[:0]
	for _, s := range listed {
		r.live[s.GetSessionId()] = s
		r.order = append(r.order, s.GetSessionId())
	}
	r.version++
	stateChanged := false
	// Clear /clear ending guards once the ended session has disappeared from the server's live list.
	present := make(map[string]bool, len(listed)*2)
	for id, s := range r.live {
		present[id] = true
		if conv := s.GetConversationId(); conv != "" {
			present[conv] = true
		}
	}
	for id := range d.ending {
		if !present[id] {
			delete(d.ending, id)
			stateChanged = true
		}
	}
	// Each ongoing session that belongs to this terminal now is remembered as this terminal's (ours), including descendant
	// subagents/forks/spawns. Sessions being ended by /clear are excluded until End settles.
	for grew := true; grew; {
		grew = false
		for id, s := range r.live {
			if d.isEnding(s) {
				continue
			}
			if !d.owned[id] && (d.ours(s) || d.spawnedHere(s)) {
				d.owned[id] = true
				if conv := s.GetConversationId(); conv != "" {
					d.owned[conv] = true
				}
				grew = true
				stateChanged = true
			}
		}
	}
	liveConvs := make(map[string]bool, len(listed)*2)
	for id, s := range r.live {
		if d.isEnding(s) {
			continue
		}
		liveConvs[id] = true
		if conv := s.GetConversationId(); conv != "" {
			liveConvs[conv] = true
		}
		if d.owned[id] && s.GetWaiting() && d.unhide(id, s.GetConversationId()) {
			stateChanged = true
		}
		if d.owned[id] && s.GetRelation() != relationSubagent {
			d.kept[id] = s
		}
	}
	// openIDs has the session, conversation and lineage IDs open in writable windows on this terminal.
	openIDs := map[string]bool{}
	for _, c := range d.chats {
		if c.readOnly() {
			continue
		}
		if c.id != "" {
			openIDs[c.id] = true
		}
		if c.conversation != "" {
			openIDs[c.conversation] = true
		}
		for _, prev := range c.lineage {
			if prev != "" {
				openIDs[prev] = true
			}
		}
	}
	// Prune kept snapshots once a session is no longer live on the server and not open in any window (or superseded by a continuation).
	for id, snap := range d.kept {
		if live := r.live[id]; live != nil && !d.isEnding(live) {
			continue
		}
		conv := ""
		if snap != nil {
			conv = snap.GetConversationId()
		}
		if conv != "" && liveConvs[conv] {
			delete(d.kept, id)
			delete(d.owned, id)
			delete(d.hidden, id)
			stateChanged = true
			continue
		}
		if openIDs[id] || (conv != "" && openIDs[conv]) {
			if snap != nil && (snap.GetBusy() || snap.GetWaiting()) {
				idle := proto.Clone(snap).(*agentv1.LiveSession)
				idle.Busy, idle.Waiting = false, false
				d.kept[id] = idle
				stateChanged = true
			}
			continue
		}
		delete(d.kept, id)
		delete(d.owned, id)
		delete(d.hidden, id)
		if conv != "" {
			delete(d.hidden, conv)
		}
		stateChanged = true
	}
	for id := range d.owned {
		if !liveConvs[id] && d.kept[id] == nil && !openIDs[id] {
			delete(d.owned, id)
			stateChanged = true
		}
	}
	for key := range d.hidden {
		if !liveConvs[key] && !openIDs[key] && d.kept[key] == nil {
			delete(d.hidden, key)
			stateChanged = true
		}
	}
	cmds := []tea.Cmd{d.heard(before), r.preview(before)}
	for _, tell := range r.watchers {
		cmds = append(cmds, tell())
	}
	// The bar and the windows that draw subagents are drawn again only when something they show changed, not for what a session is doing
	// word by word
	if !barChanged(before, r.live) && !stateChanged {
		return tea.Batch(cmds...)
	}
	for _, c := range d.chats {
		if len(c.spawn.agents) > 0 || len(r.subagentsOf(c)) > 0 || c.tree != nil {
			cmds = append(cmds, c.kit.WM.Touch(c), c.ticking())
		}
	}
	d.restatus()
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
			// A preview is a stored message, kept as the one line a name takes from it
			for _, session := range response.GetSessions() {
				read[session.GetId()] = safeLine(session.GetPreview())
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
			was.GetConversationId() != s.GetConversationId() || was.GetSubagentId() != s.GetSubagentId() ||
			was.GetDirectory() != s.GetDirectory() || was.GetProject() != s.GetProject() || was.GetGitBranch() != s.GetGitBranch() {
			return true
		}
	}
	return false
}

// watch runs tell each time the sessions change, until the caller calls the returned function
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
// parents unless they are waiting for user input, so blocked subagents always surface in status.Notice and waitingScreen.
func (r *registry) unshown() []*agentv1.LiveSession {
	var out []*agentv1.LiveSession
	for _, id := range r.order {
		s := r.live[id]
		if s == nil || r.desk.isEnding(s) {
			continue
		}
		if !(r.desk.ours(s) || r.desk.spawnedHere(s)) {
			continue
		}
		if s.GetRelation() == relationSubagent && !s.GetWaiting() {
			continue
		}
		if r.desk.showing(cmp.Or(s.GetConversationId(), id)) == nil && r.desk.showing(id) == nil {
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
	if s == nil || d.isEnding(s) {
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
	if s == nil || d.isEnding(s) {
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
			parent = d.registry.conversation(pid)
		}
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
// non-subagent sessions switched away from in shared windows while still ongoing.
func (d *desk) mine() []*agentv1.LiveSession {
	var out []*agentv1.LiveSession
	seen := map[string]bool{}
	add := func(s *agentv1.LiveSession) {
		if s == nil || d.isEnding(s) || seen[s.GetSessionId()] {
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
		if c.readOnly() || (c.id != "" && seen[c.id]) || (c.conversation != "" && seen[c.conversation]) || seen[c.Key()] {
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
		if k == nil || d.isEnding(k) || (k.GetConversationId() != "" && seen[k.GetConversationId()]) {
			continue
		}
		// Never surface frozen Busy/Waiting flags for a fallback snapshot that is not currently in r.live.
		if d.registry.live[id] == nil && (k.GetBusy() || k.GetWaiting()) {
			idle := proto.Clone(k).(*agentv1.LiveSession)
			idle.Busy, idle.Waiting = false, false
			k = idle
		}
		add(k)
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
// stays the same while its window is open. No place shows a session id instead. The title and the first message are stored text, so
// both go through safe first, and a title with nothing left after that gives way to the first words.
func sessionTitle(title, first string, number int) string {
	if title = safeLine(title); title != "" {
		return title
	}
	if words := firstWords(safe(first), nameWidth); words != "" {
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
		first = cmp.Or(safeLine(s.GetGoal()), first)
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
// each family in its stable colour with the sessions under it as marks after it, omitting sessions the user hid from the bar (unless they
// become blocked/urgent, which unhides them automatically), and reporting the hidden count in status.Hidden. Every entry is named by nameOf.
func (d *desk) entries(status *wm.Status) {
	roots, under := d.families()
	hidden := 0
	for _, s := range roots {
		rootSig := d.signalOf(s)
		if rootSig == wm.Blocked {
			d.unhide(s.GetSessionId(), s.GetConversationId())
		}
		kids := under[s.GetSessionId()]
		for _, child := range kids {
			if d.signalOf(child) == wm.Blocked {
				d.unhide(child.GetSessionId(), child.GetConversationId())
				d.unhide(s.GetSessionId(), s.GetConversationId())
			}
		}
		if d.isHidden(s) {
			hidden += 1 + len(kids)
			continue
		}
		e := wm.Entry{Key: s.GetSessionId(), Title: d.nameOf(s), Signal: rootSig, Front: d.fronts(s), Family: d.familyOf(s)}
		for _, child := range kids {
			if d.isHidden(child) {
				hidden++
				continue
			}
			e.Children = append(e.Children, wm.Child{Key: child.GetSessionId(), Title: d.nameOf(child),
				Relation: child.GetRelation(), Signal: d.signalOf(child), Front: d.fronts(child)})
		}
		status.Sessions = append(status.Sessions, e)
	}
	status.Hidden = hidden
	status.Open, status.More = d.openEntry, "open."+sessionsScreen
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

// familyForest groups this terminal's ongoing sessions into family trees indexed by session id, conversation id, and open window lineage
// so context compaction never detaches child sessions from their parent family. Roots and sibling groups are ordered by start time, and
// descendants are returned in DFS pre-order so children and grandchildren stay nested directly beneath their actual parent.
func (d *desk) familyForest() ([]*agentv1.LiveSession, map[string][]*agentv1.LiveSession, []ongoingRow) {
	listed := d.mine()
	held := make(map[string]*agentv1.LiveSession, len(listed)*2)
	for _, s := range listed {
		held[s.GetSessionId()] = s
	}
	for _, s := range listed {
		if conv := s.GetConversationId(); conv != "" && held[conv] == nil {
			held[conv] = s
		}
		c := d.showing(s.GetSessionId())
		if c == nil && s.GetConversationId() != "" {
			c = d.showing(s.GetConversationId())
		}
		if c != nil {
			for _, prev := range c.lineage {
				if prev != "" && held[prev] == nil {
					held[prev] = s
				}
			}
		}
	}
	compare := func(a, b *agentv1.LiveSession) int {
		at, bt := d.startOf(a), d.startOf(b)
		aKnown, bKnown := !at.IsZero(), !bt.IsZero()
		switch {
		case aKnown && bKnown:
			if c := at.Compare(bt); c != 0 {
				return c
			}
		case aKnown != bKnown:
			if aKnown {
				return -1
			}
			return 1
		}
		return strings.Compare(a.GetSessionId(), b.GetSessionId())
	}
	directParent := func(s *agentv1.LiveSession) *agentv1.LiveSession {
		if !slices.Contains(childRelations, s.GetRelation()) {
			return nil
		}
		pid := s.GetParentId()
		if pid == "" {
			return nil
		}
		p := held[pid]
		if p == nil || p.GetSessionId() == s.GetSessionId() {
			return nil
		}
		return p
	}
	hasCycle := func(s *agentv1.LiveSession) bool {
		seen := map[string]bool{s.GetSessionId(): true}
		for cur := directParent(s); cur != nil; cur = directParent(cur) {
			if seen[cur.GetSessionId()] {
				return true
			}
			seen[cur.GetSessionId()] = true
		}
		return false
	}
	var roots []*agentv1.LiveSession
	childrenOf := map[string][]*agentv1.LiveSession{}
	for _, s := range listed {
		p := directParent(s)
		if p == nil || hasCycle(s) {
			roots = append(roots, s)
			continue
		}
		childrenOf[p.GetSessionId()] = append(childrenOf[p.GetSessionId()], s)
	}
	slices.SortStableFunc(roots, compare)
	for pid := range childrenOf {
		slices.SortStableFunc(childrenOf[pid], compare)
	}
	under := make(map[string][]*agentv1.LiveSession, len(roots))
	rows := make([]ongoingRow, 0, len(listed))
	visited := make(map[string]bool, len(listed))
	var walk func(node, root *agentv1.LiveSession, depth int)
	walk = func(node, root *agentv1.LiveSession, depth int) {
		id := node.GetSessionId()
		if visited[id] {
			return
		}
		visited[id] = true
		rows = append(rows, ongoingRow{s: node, root: root, depth: depth})
		if depth > 0 {
			under[root.GetSessionId()] = append(under[root.GetSessionId()], node)
		}
		for _, child := range childrenOf[id] {
			walk(child, root, depth+1)
		}
	}
	for _, root := range roots {
		walk(root, root, 0)
	}
	return roots, under, rows
}

// families returns this terminal's sessions (desk.mine) in families: the sessions started under none of them by order of start, and under
// each the sessions started under it or under those in DFS pre-order by start time.
func (d *desk) families() ([]*agentv1.LiveSession, map[string][]*agentv1.LiveSession) {
	roots, under, _ := d.familyForest()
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
	return c != nil && (c.id == s.GetSessionId() || (c.id == "" && c.Key() == s.GetSessionId()) || (c.conversation != "" && c.conversation == s.GetConversationId()))
}

// ongoingRow is one row in this terminal's session tree: the session, its family root, and its depth under that root.
type ongoingRow struct {
	s     *agentv1.LiveSession
	root  *agentv1.LiveSession
	depth int
}

// openEntry focuses the window that shows a bar entry's session, or opens the session in the shared window.
func (d *desk) openEntry(key string) tea.Cmd {
	changed := false
	if d.fresh[key] {
		delete(d.fresh, key)
		changed = true
	}
	if d.unhide(key) {
		changed = true
	}
	if live := d.registry.of(key); live != nil && d.unhide(live.GetConversationId()) {
		changed = true
	} else if k := d.kept[key]; k != nil && d.unhide(k.GetConversationId()) {
		changed = true
	}
	if changed {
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

// runBy returns a sentence about who runs or created a session that a window here may not write: another process with its purpose,
// computer and process id, another terminal on the same server, or the server itself.
func runBy(owner *sessionsv1.Owner, holder, host string) string {
	pid := ""
	if owner.GetPid() > 0 {
		pid = " (pid " + strconv.Itoa(int(owner.GetPid())) + ")"
	}
	// The computer's name is stored with the session's owner, so it is drawn through safeLine
	where := ""
	if h := safeLine(owner.GetHost()); h != "" && h != host {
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
		return "Another process" + where + pid + " created this session (read-only)."
	case holder != "":
		return "Another terminal on this server runs this session."
	}
	return "The server runs this session."
}

// runner returns a few words about who runs or created a session that a window here may not write, for a list's state column.
func runner(owner *sessionsv1.Owner, holder string) string {
	switch {
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "server":
		return "run by a server"
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "command":
		return "run by a command"
	case owner.GetProcess() != "" && !owner.GetHere() && owner.GetPurpose() == "window":
		return "in another terminal"
	case owner.GetProcess() != "" && !owner.GetHere():
		return "from another process"
	case holder != "":
		return "in another terminal"
	}
	return "run by the server"
}

// hostName returns the name of this computer, which separates a process here from a process on another computer
func hostName() string {
	host, _ := os.Hostname()
	return host
}
