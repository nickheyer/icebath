package app

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const sessionsContext = "agent.sessions"

// Sessions each list of the screen reads, at most
const sessionLimit = 200

// Least time between the starts of two reads of the sessions, so a store that changes fast, as it does while a session works, is read at
// most twice a second
const sessionsSpacing = 500 * time.Millisecond

var sessionsKeys = []keys.Action{
	// Typing filters the list, so these keys follow the leader. The list's text keys leave ctrl+t free for clone.
	{ID: "agent.sessions.beside", Context: sessionsContext, Label: "open beside", Doc: "Open the session in a new window beside this one"},
	{ID: "agent.sessions.space", Context: sessionsContext, Label: "new space", Doc: "Open the session in a new space"},
	{ID: "agent.sessions.clone", Context: sessionsContext, Label: "clone", Doc: "Clone the session into a new session of this terminal", Default: []string{"ctrl+t"}},
	{ID: "agent.sessions.pin", Context: sessionsContext, Label: "pin", Doc: "Pin the session, or unpin it"},
	{ID: "agent.sessions.archive", Context: sessionsContext, Label: "archive", Doc: "Archive the session, or bring it back"},
	{ID: "agent.sessions.archived", Context: sessionsContext, Label: "show archived", Doc: "Show archived sessions too, or hide them"},
	{ID: "agent.sessions.export", Context: sessionsContext, Label: "save to file", Doc: "Save the session to a file"},
	{ID: "agent.sessions.prune", Context: sessionsContext, Label: "delete old", Doc: "Delete sessions you have not used for a while"},
	{ID: "agent.sessions.new", Context: sessionsContext, Label: "new session", Doc: "Start a new session"},
	{ID: "agent.sessions.more", Context: sessionsContext, Label: "more", Doc: "Show everything you can do with the session and the list", Default: []string{"ctrl+o"}},
	keys.Leading("sessions", "agent.sessions.beside", "open beside", "Open the session in a new window beside this one", "V"),
	keys.Leading("sessions", "agent.sessions.space", "new space", "Open the session in a new space", "ctrl+o"),
	keys.Leading("sessions", "agent.sessions.pin", "pin", "Pin the session, or unpin it", "ctrl+p"),
	keys.Leading("sessions", "agent.sessions.archive", "archive", "Archive the session, or bring it back", "ctrl+a"),
	keys.Leading("sessions", "agent.sessions.archived", "show archived", "Show archived sessions too, or hide them", "ctrl+v"),
	keys.Leading("sessions", "agent.sessions.export", "save to file", "Save the session to a file", "ctrl+f"),
	keys.Leading("sessions", "agent.sessions.prune", "delete old", "Delete sessions you have not used for a while", "ctrl+d"),
	keys.Leading("sessions", "agent.sessions.new", "new session", "Start a new session", "ctrl+n"),
}

// Session the screen lists, with what the server that answers says it does when it runs it, the words a search reads besides its cells
// and its folder as the detail names it, both made as it was read
type listing struct {
	session *sessionsv1.Session
	words   string
	folder  string
}

// Screen of every session of a profile: those a process runs and those only stored
type browser struct {
	desk *desk
	// Window the screen was opened from, which a session opened from the list takes the place of
	from *chat
	hub  *cards.Hub
	list *cards.List
	rows []listing
	// Profile whose sessions are listed, the terminal's when empty
	profile string
	// Archived sessions are listed too
	archived bool
	loaded   bool
	err      error
	// Count that moves each time the sessions are read again, and the rows as last made of them
	version int
	memo    rowsMemo
	// What each row says of the session, and the lines of the detail of each row as last said, for the rows as last made
	states  []string
	details []sessionDetail
	// Ends as the screen closes, and with it the watch of the store and the reads under way
	ctx context.Context
	// A read of the sessions runs, and another was asked for meanwhile, which follows it once the spacing between reads passed
	reading, again bool
	// The note under the list says the sessions are being read again at the person's asking, until that read is in
	noted bool
}

// Lines of the detail of one row as last said, with whether the list showed the first message and the count of messages then, which the
// lines say where the row does not
type sessionDetail struct {
	ok, preview, count bool
	lines              []string
}

// What a session is called in a note or a question: its title, else "this session"
func (b *browser) name(row listing) string {
	return cmp.Or(strs.Line(row.session.GetTitle()), "this session")
}

// What a session is called in its row: its title, and for one that has none yet the word for that. Its first message stands beside it
func (b *browser) titled(row listing) string {
	if title := row.session.GetTitle(); title != "" {
		return title
	}
	return render.Dim("Untitled", b.desk.kit.Env.Theme)
}

// What the server that answers says of the session while it runs it, nil while it does not
func (b *browser) live(row listing) *agentv1.LiveSession {
	return b.desk.registry.of(row.session.GetId())
}

// Whether this terminal may write the session: no live process runs it, or the server that answers runs it for this terminal
func (b *browser) writable(row listing) bool { return b.runBy(row) == "" }

// Who runs the session when this terminal may not write it, empty when it may
func (b *browser) runBy(row listing) string {
	return b.desk.runByOf(row.session.GetId(), row.session.GetOwner())
}

// Whether the server runs the session for this terminal now, which a close stops
func (b *browser) running(row listing) bool {
	live := b.live(row)
	return live != nil && live.GetMine()
}

// Columns of the list: the name, what the session is doing, the first message, how many messages and when it was last used
var sessionColumns = []render.Column{{Title: "Session"}, {}, {Title: "First message", Flex: 1, Whole: true}, {Title: "Messages", Right: true},
	{Title: "Last used", Right: true}}

func (b *browser) open(filter string) tea.Cmd {
	kit := b.desk.kit
	t := kit.Env.Theme
	// The screen's watch of the store and its reads end as it closes
	ctx, stop := context.WithCancel(kit.Env.Ctx)
	b.ctx = ctx
	b.list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Sessions",
		Glyph:   t.Glyphs.Sessions,
		Key:     "sessions",
		Context: cards.HubContext,
		Shared:  []string{sessionsContext},
		Primary: "hub.use",
		Pick:    true,
		Bar:     true,
		Columns: sessionColumns,
		Yield:   []int{3, 4},
		// Made again only once the sessions were read again, what the server runs changed, a window opened or closed here, the look changed
		// or the day turned; the details said of the rows before are forgotten then
		Rows: func() [][]string {
			t := kit.Env.Theme
			key := strconv.Itoa(b.version) + ":" + strconv.FormatUint(b.desk.registry.version, 10) + ":" + strconv.Itoa(b.desk.windows) + dayLook(t)
			return b.memo.of(key, func() [][]string {
				rows := make([][]string, len(b.rows))
				b.states, b.details = make([]string, len(b.rows)), make([]sessionDetail, len(b.rows))
				for i, row := range b.rows {
					b.states[i] = b.state(row)
					cells := []string{b.titled(row), render.Dim(b.states[i], t), render.Dim(strs.Line(row.session.GetPreview()), t), "",
						render.Dim(when(row.session), t)}
					if n := row.session.GetMessages(); n > 0 {
						cells[3] = render.Dim(strconv.FormatInt(n, 10), t)
					}
					if row.session.GetArchived() {
						cells[0] = render.Dim(cells[0], t)
					}
					rows[i] = cells
				}
				return rows
			})
		},
		Words: func(i int) string { return b.rows[i].words },
		// Asked of every row to size the pane, so each row's lines are said once for the rows as made and the columns in view
		Detail: func(i int) []string {
			if i < 0 || i >= len(b.rows) || i >= len(b.details) {
				return nil
			}
			preview, count := b.list.Shows(2), b.list.Shows(3)
			if d := b.details[i]; d.ok && d.preview == preview && d.count == count {
				return d.lines
			}
			lines := b.detail(i)
			b.details[i] = sessionDetail{ok: true, preview: preview, count: count, lines: lines}
			return lines
		},
		Status: func() string {
			if b.archived {
				return "Archived sessions shown"
			}
			return ""
		},
		Empty: func() string {
			if b.err != nil {
				return "Your sessions could not be read. " + tui.Reason(b.err) + " " + kit.Env.Keys.Display("hub.refresh") + " tries again."
			}
			return tui.Waiting(b.loaded, nil, "No sessions yet. "+kit.Env.Keys.Reach("agent.sessions.new")+" starts one.")
		},
		Free: map[string]bool{"hub.refresh": true, "agent.sessions.new": true, "agent.sessions.archived": true, "agent.sessions.prune": true,
			"agent.sessions.more": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return []wm.Hint{{Action: "agent.sessions.new"}, b.archivedHint(), {Action: "agent.sessions.prune"}, {Action: "agent.sessions.more"}}
			}
			return b.hints(b.rows[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":                 func(_ *cards.List, i int) tea.Cmd { return b.use(b.rows[i].session) },
			"agent.sessions.new":      func(*cards.List, int) tea.Cmd { return b.fresh() },
			"hub.rename":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.edit":                func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.remove":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.remove) },
			"hub.refresh":             func(*cards.List, int) tea.Cmd { return b.reread() },
			"agent.sessions.beside":   func(_ *cards.List, i int) tea.Cmd { return b.beside(b.rows[i].session) },
			"agent.sessions.space":    func(_ *cards.List, i int) tea.Cmd { return b.space(b.rows[i].session) },
			"agent.sessions.clone":    func(_ *cards.List, i int) tea.Cmd { return b.clone(b.rows[i]) },
			"agent.sessions.pin":      func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.pin) },
			"agent.sessions.archive":  func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.archive) },
			"agent.sessions.archived": func(*cards.List, int) tea.Cmd { return b.showArchived() },
			"agent.sessions.export":   func(_ *cards.List, i int) tea.Cmd { return b.export(b.rows[i]) },
			"agent.sessions.prune":    func(*cards.List, int) tea.Cmd { return b.prune() },
			"agent.sessions.more": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(b.rows) {
					return b.more(nil)
				}
				return b.more(&b.rows[i])
			},
		},
	})
	b.list.ToggleDetail()
	if filter != "" {
		b.list.Filter(filter)
	}
	b.hub = kit.Hub("sessions", b.list)
	// The rows follow what the server runs while the screen shows
	unwatch := b.desk.registry.watch(func() tea.Cmd {
		b.list.Refresh()
		return kit.WM.Touch(b.hub)
	})
	b.hub.OnClose(func() tea.Cmd {
		unwatch()
		stop()
		return nil
	})
	return tea.Batch(kit.WM.ShowOverlay(b.hub), b.load(), b.watch(ctx))
}

// Button that shows the archived sessions too, or hides them again
func (b *browser) archivedHint() wm.Hint {
	if b.archived {
		return wm.Hint{Action: "agent.sessions.archived", Label: "hide archived"}
	}
	return wm.Hint{Action: "agent.sessions.archived"}
}

// Buttons for a session, most used first. A session this terminal may not write is opened, read or cloned only; one a window here shows is
// gone to; any other is opened beside, renamed, closed or deleted too
func (b *browser) hints(row listing) []wm.Hint {
	shown := b.desk.showing(row.session.GetId()) != nil
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	switch {
	case shown:
		hints[0].Label = "go to window"
	case !b.writable(row):
		hints[0].Label = "view"
		return append(hints, wm.Hint{Action: "agent.sessions.clone"}, wm.Hint{Action: "agent.sessions.more"})
	default:
		hints = append(hints, wm.Hint{Action: "agent.sessions.beside"})
	}
	hints = append(hints, wm.Hint{Action: "hub.rename"})
	switch {
	case shown:
		hints = append(hints, b.pinHint(row))
	case b.running(row):
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "close"})
	default:
		hints = append(hints, wm.Hint{Action: "hub.remove", Label: "delete"})
	}
	return append(hints, wm.Hint{Action: "agent.sessions.more"})
}

// Button that pins the session, or unpins it
func (b *browser) pinHint(row listing) wm.Hint {
	if row.session.GetPinned() {
		return wm.Hint{Action: "agent.sessions.pin", Label: "unpin"}
	}
	return wm.Hint{Action: "agent.sessions.pin"}
}

// Everything the screen does, with the highlighted session and with the list, in a view of its own, each row with the key that does it
// straight from the list
func (b *browser) more(row *listing) tea.Cmd {
	var deeds []deed
	title := "Sessions"
	if row != nil {
		r := *row
		session := r.session
		shown := b.desk.showing(session.GetId()) != nil
		title = b.name(r)
		const own = "This session"
		open := deed{"Open", own, "hub.use", "open", func() tea.Cmd { return b.use(session) }}
		switch {
		case shown:
			open.title, open.verb = "Go to the window that shows it", "go to window"
		case !b.writable(r):
			open.title, open.verb = "View it", "view"
		}
		deeds = append(deeds, open)
		if !shown {
			deeds = append(deeds,
				deed{"Open in a new window beside this one", own, "agent.sessions.beside", "open", func() tea.Cmd { return b.beside(session) }},
				deed{"Open in a new space", own, "agent.sessions.space", "open", func() tea.Cmd { return b.space(session) }})
		}
		deeds = append(deeds, deed{"Clone into a new session", own, "agent.sessions.clone", "clone", func() tea.Cmd { return b.clone(r) }},
			deed{"Save to a file", own, "agent.sessions.export", "save", func() tea.Cmd { return b.export(r) }})
		if b.writable(r) {
			pin := deed{"Pin to the top of the list", own, "agent.sessions.pin", "pin", func() tea.Cmd { return b.pin(r) }}
			if session.GetPinned() {
				pin.title, pin.verb = "Unpin", "unpin"
			}
			archive := deed{"Archive", own, "agent.sessions.archive", "archive", func() tea.Cmd { return b.archive(r) }}
			if session.GetArchived() {
				archive.title, archive.verb = "Bring back from the archive", "bring back"
			}
			deeds = append(deeds, deed{"Rename", own, "hub.rename", "rename", func() tea.Cmd { return b.rename(r) }}, pin, archive)
			switch {
			case shown:
			case b.running(r):
				deeds = append(deeds, deed{"Close, keeping it in your sessions", own, "hub.remove", "close", func() tea.Cmd { return b.remove(r) }})
			default:
				deeds = append(deeds, deed{"Delete", own, "hub.remove", "delete", func() tea.Cmd { return b.remove(r) }})
			}
		}
	}
	const all = "All sessions"
	shows := deed{"Show archived sessions too", all, "agent.sessions.archived", "show", b.showArchived}
	if b.archived {
		shows.title, shows.verb = "Hide archived sessions", "hide"
	}
	deeds = append(deeds, deed{"Start a new session", all, "agent.sessions.new", "start", b.fresh}, shows,
		deed{"Delete sessions you have not used for a while", all, "agent.sessions.prune", "choose", b.prune},
		deed{"Read the list again", all, "hub.refresh", "read again", b.reread})
	return showDeeds(b.desk.kit, b.hub, title, deeds)
}

// Opens a window of a new session in place of the screen
func (b *browser) fresh() tea.Cmd {
	return b.leave(b.desk.kit.WM.OpenHere(b.desk.start(nil, b.profile)))
}

// Lists the archived sessions too, or hides them again
func (b *browser) showArchived() tea.Cmd {
	b.archived = !b.archived
	return b.reread()
}

// Runs a change of the session the person asked for while this terminal may write it; for one another terminal or the server runs, says
// who runs it
func (b *browser) writes(row listing, change func(row listing) tea.Cmd) tea.Cmd {
	if said := b.runBy(row); said != "" {
		return b.hub.Fail(said + " Clone it to change it here.")
	}
	return change(row)
}

// What a session is doing in a few words: shown in the window the screen came from or in another, run by another terminal or the server,
// waiting for an answer, working, or run here; then whether it is pinned or archived. Nothing for one that is only stored
func (b *browser) state(row listing) string {
	var words []string
	id, live := row.session.GetId(), b.live(row)
	shown, other := b.desk.showing(id), b.desk.runnerOf(id, row.session.GetOwner())
	switch {
	case shown != nil && shown == b.from:
		words = append(words, "in this window")
	case shown != nil:
		words = append(words, "in another window")
	}
	switch {
	case other != "":
		words = append(words, other)
	case shown != nil:
	case live.GetWaiting():
		words = append(words, "waiting for you")
	case live.GetBusy():
		words = append(words, "working")
	case live != nil:
		words = append(words, "running")
	}
	if row.session.GetPinned() {
		words = append(words, "pinned")
	}
	if row.session.GetArchived() {
		words = append(words, "archived")
	}
	return strings.Join(words, ", ")
}

// When a session was last active: the time today, else the day
func when(s *sessionsv1.Session) string {
	at := s.GetUpdated()
	if at == nil {
		at = s.GetCreated()
	}
	if at == nil {
		return ""
	}
	return render.When(at.AsTime())
}

// Where a session was started, in words: this app, the command line, a scheduled job, a subagent or the chat app of that name
func origin(source string) string {
	switch source {
	case "":
		return ""
	case "tui":
		return "icebath"
	case "cli":
		return "the command line"
	case "cron":
		return "a scheduled job"
	case "subagent":
		return "a subagent"
	}
	return strs.Capital(source)
}

// How a session came from another one, in words; empty for one that came from none
func relation(kind string) string {
	switch kind {
	case "continuation":
		return "Continues an earlier session"
	case "branch":
		return "A clone of another session"
	case relationSubagent:
		return "A subagent of another session"
	case "fork":
		return "Started from another session"
	case "spawned":
		return "Started by another session"
	}
	return ""
}

// Lines under the list about the session of row i beyond what its row says: its first message and how many messages it has where the row
// has no room for them, who runs it when another terminal or the server does, why it was archived or that it is only stored, then its
// model, account, profile, origin and folder, its tool calls, when it was used and what it cost, and last the id that /resume takes
func (b *browser) detail(i int) []string {
	t := b.desk.kit.Env.Theme
	row := b.rows[i]
	s := row.session
	var lines []string
	if preview := strs.Line(s.GetPreview()); preview != "" && !b.list.Shows(2) {
		lines = append(lines, "Started with: "+preview)
	}
	switch said := b.runBy(row); {
	case said != "":
		lines = append(lines, render.Warm(said+" You can view it or clone it.", t))
	case s.GetAutoArchived():
		lines = append(lines, "It was archived because it was not used for a while.")
	case i < len(b.states) && b.states[i] == "":
		lines = append(lines, "Kept in your sessions.")
	}
	var facts []string
	if model := strings.TrimPrefix(s.GetProvider()+"/"+s.GetModel(), "/"); s.GetModel() != "" {
		if from := s.GetRouteFrom(); from != "" {
			model += " · " + from
		}
		facts = append(facts, "Model: "+model)
	}
	if effort := s.GetEffort(); effort != "" {
		facts = append(facts, "Effort: "+provider.EffortTitle(effort))
	}
	if speed := s.GetSpeed(); speed != "" && speed != provider.SpeedNormal {
		facts = append(facts, "Speed: "+provider.SpeedTitle(speed))
	}
	if account := s.GetAccount(); account != "" {
		facts = append(facts, "Account: "+account)
	}
	if s.GetProfile() != "" {
		facts = append(facts, "Profile: "+s.GetProfile())
	}
	if from := origin(s.GetSource()); from != "" {
		facts = append(facts, "Started from "+from)
	}
	if from := relation(s.GetRelation()); from != "" {
		facts = append(facts, from)
	}
	if live := b.live(row); live.GetWatchers() > 1 {
		facts = append(facts, "Watched by "+strs.Count(int(live.GetWatchers()), "terminal"))
	}
	if row.folder != "" {
		facts = append(facts, "Folder: "+row.folder)
	}
	if s.GetGitBranch() != "" {
		facts = append(facts, "Git branch: "+s.GetGitBranch())
	}
	if len(facts) > 0 {
		lines = append(lines, render.Dim(strings.Join(facts, " · "), t))
	}
	var size []string
	if !b.list.Shows(3) {
		size = append(size, strs.Count(int(s.GetMessages()), "message"))
	}
	if n := s.GetToolCalls(); n > 0 {
		size = append(size, strs.Count(int(n), "tool call"))
	}
	if at := activity(s); at != nil {
		size = append(size, "Last used "+at.AsTime().Local().Format("Jan 2 15:04"))
	}
	if cost := cmp.Or(s.GetUsage().GetActualCost(), s.GetUsage().GetEstimatedCost()); cost > 0 {
		size = append(size, "Cost "+money(cost))
	}
	if s.GetYolo() {
		size = append(size, "Approvals skipped")
	}
	if len(size) > 0 {
		lines = append(lines, render.Dim(strings.Join(size, " · "), t))
	}
	return append(lines, render.Dim("Id: "+s.GetId()+", which /resume takes", t))
}

func (b *browser) leave(cmd tea.Cmd) tea.Cmd {
	return tea.Batch(b.desk.kit.WM.DismissCard(b.hub), cmd)
}

// Reads the sessions again, or once the read that runs is in when one runs: reads never overlap, and however often one is asked for
// meanwhile, one more follows
func (b *browser) load() tea.Cmd {
	if b.reading {
		b.again = true
		return nil
	}
	b.reading = true
	return b.read()
}

// Reads the sessions again at the person's asking, the note under the list saying so until that read is in
func (b *browser) reread() tea.Cmd {
	b.hub.Busy("Reading your sessions...")
	b.noted = true
	return b.load()
}

// Reads the stored sessions of the profile, and those the windows of this terminal show that the list leaves out, the cursor kept on its
// session; running ones first, then by when they were active. What runs comes from the registry as the rows are made. The read asked for
// meanwhile follows once the spacing since this one started passed
func (b *browser) read() tea.Cmd {
	ctx, archived, started, listed := b.ctx, b.archived, time.Now(), b.profile
	// Sessions the windows here show, read on the app's loop, each read on the profile it runs on
	var showing []string
	on := map[string]string{}
	for _, c := range b.desk.chats {
		if c.id != "" && !slices.Contains(showing, c.id) {
			showing, on[c.id] = append(showing, c.id), c.on()
		}
	}
	return tui.Async(func() func() tea.Cmd {
		stored, err := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: sessionLimit, IncludeArchived: archived,
			Profile: listed}})
		rows := []listing{}
		seen := map[string]bool{}
		for _, session := range stored.GetSessions() {
			seen[session.GetId()] = true
			rows = append(rows, listing{session: session})
		}
		// The sessions of this terminal's windows that the stored list left out, empty ones among them, read by their ids in one list a
		// profile: the sessions alone, never their messages
		missing := map[string][]string{}
		var profilesMissing []string
		for _, id := range showing {
			if seen[id] {
				continue
			}
			if _, known := missing[on[id]]; !known {
				profilesMissing = append(profilesMissing, on[id])
			}
			missing[on[id]] = append(missing[on[id]], id)
		}
		for _, name := range profilesMissing {
			got, failed := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: missing[name], Profile: name,
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true}})
			if failed != nil {
				continue
			}
			for _, session := range got.GetSessions() {
				if id := session.GetId(); !seen[id] {
					seen[id] = true
					rows = append(rows, listing{session: session})
				}
			}
		}
		// What a search reads of each and its folder as the detail names it, made here once rather than on the loop as rows are drawn
		for i := range rows {
			s := rows[i].session
			rows[i].words = s.GetId() + " " + s.GetDirectory() + " " + s.GetModel() + " " + s.GetOwner().GetHost()
			if s.GetDirectory() != "" {
				rows[i].folder = fsx.Tilde(s.GetDirectory())
			}
		}
		slices.SortStableFunc(rows, func(x, y listing) int {
			return cmp.Or(compareTrue(!x.session.GetArchived(), !y.session.GetArchived()), compareTrue(x.session.GetPinned(), y.session.GetPinned()),
				compareTrue(x.session.GetOwner().GetProcess() != "", y.session.GetOwner().GetProcess() != ""),
				-compareTime(activity(x.session), activity(y.session)))
		})
		return func() tea.Cmd {
			if ctx.Err() != nil {
				b.reading, b.again = false, false
				return nil
			}
			cmd := b.take(rows, archived, err)
			if !b.again {
				b.reading = false
				return cmd
			}
			b.again = false
			// Still reading through the spacing, so whatever asks meanwhile is answered by the read that follows
			return tea.Batch(cmd, tui.Async(func() func() tea.Cmd {
				select {
				case <-time.After(sessionsSpacing - time.Since(started)):
				case <-ctx.Done():
				}
				return func() tea.Cmd {
					if ctx.Err() != nil {
						b.reading = false
						return nil
					}
					return b.read()
				}
			}))
		}
	})
}

// Takes in the sessions read, the cursor kept on its session; nothing when the archived sessions were shown or hidden since they were
// asked for, which the read that follows answers
func (b *browser) take(rows []listing, archived bool, err error) tea.Cmd {
	if b.noted && !b.again {
		b.noted = false
		if b.hub.Waiting() {
			b.hub.Quiet()
		}
	}
	if archived != b.archived {
		return nil
	}
	selected := ""
	if i := b.list.Index(); i >= 0 && i < len(b.rows) {
		selected = b.rows[i].session.GetId()
	} else if !b.loaded && b.from != nil {
		selected = b.from.id
	}
	b.rows, b.loaded, b.version = rows, true, b.version+1
	b.err = nil
	if err != nil && len(rows) == 0 {
		b.err = err
	}
	b.list.Refresh()
	for i, row := range b.rows {
		if row.session.GetId() == selected {
			b.list.Select(i)
		}
	}
	if err != nil && len(rows) > 0 {
		return b.hub.Fail("Your stored sessions could not be read, so only those of your windows are listed. " + tui.Reason(err))
	}
	return nil
}

// Orders true before false
func compareTrue(x, y bool) int {
	switch {
	case x && !y:
		return -1
	case !x && y:
		return 1
	}
	return 0
}

func activity(s *sessionsv1.Session) *timestamppb.Timestamp {
	if s.GetUpdated() != nil {
		return s.GetUpdated()
	}
	return s.GetCreated()
}

func compareTime(x, y *timestamppb.Timestamp) int {
	return x.AsTime().Compare(y.AsTime())
}

// Reloads whenever the store says its sessions changed, until the screen closes. A store changes in bursts while a session works, so a
// change the loop has not taken yet stands for those that come after it: one message at a time reaches the loop, and the read it starts
// sees every change before it
func (b *browser) watch(ctx context.Context) tea.Cmd {
	kit := b.desk.kit
	return func() tea.Msg {
		stream, err := b.desk.sessions.Watch(ctx, &sessionsv1.WatchRequest{})
		if err != nil {
			return nil
		}
		defer stream.Close()
		var told atomic.Bool
		for {
			if _, err := stream.Receive(); err != nil {
				return nil
			}
			if told.Swap(true) {
				continue
			}
			kit.Apply(func() tea.Cmd {
				told.Store(false)
				if ctx.Err() != nil {
					return nil
				}
				return b.load()
			})
		}
	}
}

// Shows the session in a window that takes the place of the one the screen was opened from, or goes to the window that shows it; in a
// new window when the screen came from none
func (b *browser) use(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	if b.from != nil && kit.WM.Has(b.from.Key()) {
		return b.leave(b.desk.swap(b.from, session, ""))
	}
	return b.leave(b.desk.show(session))
}

// Opens the session in a new window beside the windows of the space, or goes to the window that shows it
func (b *browser) beside(session *sessionsv1.Session) tea.Cmd {
	return b.leave(b.desk.show(session))
}

// Opens the session in a new space of its own, or goes to the window that shows it
func (b *browser) space(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	c := b.desk.start(session, "")
	if have, _ := kit.WM.Find(c.Key()); have != nil {
		return b.leave(kit.WM.Focus(have))
	}
	space, cmd := kit.WM.AddWorkspace(c.Key(), c)
	return b.leave(tea.Batch(cmd, kit.WM.Switch(kit.WM.IndexOf(space)), kit.WM.Focus(c)))
}

// Clones the session into a new session of this terminal, shown in a window that takes the place of the one the screen came from, or in
// a new window
func (b *browser) clone(row listing) tea.Cmd {
	kit := b.desk.kit
	name, session := b.name(row), row.session
	b.hub.Busy("Cloning " + name + "...")
	return tui.Call(b.hub, func() (*sessionsv1.BranchResponse, error) {
		return b.desk.sessions.Branch(kit.Env.Ctx, &sessionsv1.BranchRequest{Id: session.GetId(), Profile: session.GetProfile(), Source: "tui"})
	}, func(response *sessionsv1.BranchResponse) tea.Cmd {
		b.hub.Quiet()
		return b.use(response.GetSession())
	})
}

// Refusal of a change to a session this terminal may not write, which says who runs it
func (b *browser) notWritable(row listing) tea.Cmd {
	return b.hub.Fail(b.runBy(row) + " Clone it to change it here.")
}

func (b *browser) rename(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	kit := b.desk.kit
	name := b.name(row)
	session := row.session
	field := cards.Field{Label: "Title", Value: session.GetTitle()}
	return kit.Ask(b.hub, "Rename "+name, field, "Rename", func(title string) tea.Cmd {
		if title == "" || title == session.GetTitle() {
			return nil
		}
		b.hub.Busy("Renaming " + name + "...")
		return tui.Call(b.hub, func() (*sessionsv1.RenameResponse, error) {
			return b.desk.sessions.Rename(kit.Env.Ctx, &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile()})
		}, func(response *sessionsv1.RenameResponse) tea.Cmd {
			return tea.Batch(b.hub.Done(name+" is now called "+cmp.Or(response.GetTitle(), title)+"."), b.load())
		})
	})
}

func (b *browser) pin(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	kit := b.desk.kit
	pinned := !row.session.GetPinned()
	if pinned {
		b.hub.Busy("Pinning " + b.name(row) + "...")
	} else {
		b.hub.Busy("Unpinning " + b.name(row) + "...")
	}
	return tui.Call(b.hub, func() (*sessionsv1.MarkResponse, error) {
		return b.desk.sessions.Mark(kit.Env.Ctx, &sessionsv1.MarkRequest{Id: row.session.GetId(), Pinned: &pinned, Profile: row.session.GetProfile()})
	}, func(*sessionsv1.MarkResponse) tea.Cmd {
		done := b.name(row) + " is now pinned to the top."
		if !pinned {
			done = b.name(row) + " is no longer pinned."
		}
		return tea.Batch(b.hub.Done(done), b.load())
	})
}

func (b *browser) archive(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	kit := b.desk.kit
	archived := !row.session.GetArchived()
	if archived && b.desk.showing(row.session.GetId()) != nil {
		return b.hub.Fail(b.name(row) + " is open in a window. Close the window first, then archive the session.")
	}
	if archived {
		b.hub.Busy("Archiving " + b.name(row) + "...")
	} else {
		b.hub.Busy("Bringing " + b.name(row) + " back from the archive...")
	}
	return tui.Call(b.hub, func() (*sessionsv1.MarkResponse, error) {
		return b.desk.sessions.Mark(kit.Env.Ctx, &sessionsv1.MarkRequest{Id: row.session.GetId(), Archived: &archived,
			Profile: row.session.GetProfile()})
	}, func(*sessionsv1.MarkResponse) tea.Cmd {
		done := b.name(row) + " is now archived."
		if !b.archived {
			if key := kit.Env.Keys.Reach("agent.sessions.archived"); key != "" {
				done += " " + key + " shows archived sessions."
			}
		}
		if !archived {
			done = b.name(row) + " is back from the archive."
		}
		return tea.Batch(b.hub.Done(done), b.load())
	})
}

// Closes a session this terminal runs, which stays stored, or deletes a stored one no process runs, after a yes; never one a window here
// shows
func (b *browser) remove(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	kit := b.desk.kit
	name, id, on := b.name(row), row.session.GetId(), row.session.GetProfile()
	if b.desk.showing(id) != nil {
		return b.hub.Fail(name + " is open in a window. Close the window first.")
	}
	if b.running(row) {
		b.list.Confirm(cards.Question{Text: "Close " + name + "? It stops running and stays in your sessions.", Verb: "Close"}, func() tea.Cmd {
			b.hub.Busy("Closing " + name + "...")
			return tui.Call(b.hub, func() (*agentv1.ShutResponse, error) {
				return b.desk.agents.Shut(kit.Env.Ctx, &agentv1.ShutRequest{SessionId: id, Profile: on})
			}, func(*agentv1.ShutResponse) tea.Cmd { return tea.Batch(b.hub.Done(name+" is now closed."), b.load()) })
		})
		return nil
	}
	b.list.Confirm(cards.Question{Text: "Delete " + name + "? Its messages are gone for good.", Verb: "Delete", Deletes: true}, func() tea.Cmd {
		b.hub.Busy("Deleting " + name + "...")
		return tui.Call(b.hub, func() (*sessionsv1.DeleteResponse, error) {
			return b.desk.sessions.Delete(kit.Env.Ctx, &sessionsv1.DeleteRequest{Id: id, Profile: on})
		}, func(*sessionsv1.DeleteResponse) tea.Cmd { return tea.Batch(b.hub.Done("Deleted "+name+"."), b.load()) })
	})
	return nil
}

// Saves the session to a file in the steps of the one save flow (save.go)
func (b *browser) export(row listing) tea.Cmd {
	return b.desk.saveFlow(b.desk.kit.Flow(b.hub, "Save to a file"), row.session.GetProfile(), row.session.GetId(), b.name(row))
}

// Opens the delete job of Session storage, the one place old sessions are deleted
func (b *browser) prune() tea.Cmd {
	return b.leave(b.desk.kit.Open(sessionsapp.Storage, profile.Join(b.profile, sessionsapp.StorageDelete)))
}

// One thing a screen does, as a row of the view that lists all it does: its words, the heading it is listed under, the keymap action whose
// key does it straight from the screen, the word on its button, and what it does
type deed struct {
	title, group, action, verb string
	run                        func() tea.Cmd
}

// View over the hub of everything a screen does, under headings, each row with the key that does it straight from the screen; enter does
// the highlighted one, the view closing first
func showDeeds(kit *tui.Kit, hub *cards.Hub, title string, deeds []deed) tea.Cmd {
	t := kit.Env.Theme
	var view *cards.List
	view = cards.NewList(kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Palette,
		Key:     hub.Key() + ":more",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Bar:     len(deeds) > 8,
		Columns: []render.Column{{}, {Right: true}},
		Rows: func() [][]string {
			rows := make([][]string, len(deeds))
			for i, d := range deeds {
				rows[i] = []string{d.title, render.Dim(kit.Env.Keys.Reach(d.action), t)}
			}
			return rows
		},
		Group: func(i int) string { return deeds[i].group },
		Empty: func() string { return "Nothing to do here." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: deeds[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return tea.Batch(hub.Close(view), deeds[i].run()) },
		},
	})
	return hub.Push(view)
}
