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
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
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
	{ID: "agent.sessions.beside", Context: sessionsContext, Label: "open beside", Doc: "Open the session in a new chat beside this one", Default: []string{"alt+b"}},
	{ID: "agent.sessions.space", Context: sessionsContext, Label: "new space", Doc: "Open the session in a new space", Default: []string{"alt+c"}},
	{ID: "agent.sessions.pin", Context: sessionsContext, Label: "pin", Doc: "Pin the session, or unpin it", Default: []string{"alt+p"}},
	{ID: "agent.sessions.archive", Context: sessionsContext, Label: "archive", Doc: "Archive the session, or bring it back", Default: []string{"alt+a"}},
	{ID: "agent.sessions.archived", Context: sessionsContext, Label: "show archived", Doc: "Show archived sessions too, or hide them", Default: []string{"alt+v"}},
	{ID: "agent.sessions.export", Context: sessionsContext, Label: "save to file", Doc: "Save the session to a file", Default: []string{"alt+e"}},
	{ID: "agent.sessions.prune", Context: sessionsContext, Label: "delete old", Doc: "Delete sessions you have not used for a while", Default: []string{"alt+x"}},
	{ID: "agent.sessions.new", Context: sessionsContext, Label: "new chat", Doc: "Open a new chat in place of the sessions", Default: []string{"alt+n"}},
	{ID: "agent.sessions.more", Context: sessionsContext, Label: "more", Doc: "Show everything you can do with the session and the list", Default: []string{"ctrl+o"}},
}

// Session the screen lists, with what it is doing when the server holds it open, the words a search reads besides its cells and its folder
// as the detail names it, both made as it was read
type listing struct {
	session *sessionsv1.Session
	live    *agentv1.LiveSession
	words   string
	folder  string
}

// Screen of every session, open on the server or stored
type browser struct {
	desk *desk
	// Chat the screen was opened from, which opening a session shows it in
	from *chat
	hub  *cards.Hub
	list *cards.List
	rows []listing
	// Profile whose stored sessions are listed, the window's when empty
	profile string
	// Archived sessions are listed too
	archived bool
	loaded   bool
	err      error
	// Count that moves each time the sessions are read again, and the rows as last made of them
	version int
	memo    rowsMemo
	// What each row says the session is doing, and the lines of the detail of each row as last said, for the rows as last made
	states  []string
	details []sessionDetail
	// Ends as the screen closes, and with it the watch of the store, the look at the open sessions and the reads under way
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

// What the rows of the list are made of besides the sessions read: the chats here and the session each shows, which a row says
func (b *browser) showing() string {
	var said strings.Builder
	for _, c := range b.desk.chats {
		if c == b.from {
			said.WriteString(">")
		}
		said.WriteString(c.id + "|")
	}
	return said.String()
}

// What a session is called in a note or a question: its title, else the start of its id
func (b *browser) name(row listing) string {
	return label(row.session.GetId(), row.session.GetTitle())
}

// What a session is called in its row: its title, and for one that has none yet the word for that, as the start of an id names nothing a
// person knows. Its first message stands beside it and its id under the list
func (b *browser) titled(row listing) string {
	if title := row.session.GetTitle(); title != "" {
		return title
	}
	return render.Dim("Untitled", b.desk.kit.Env.Theme)
}

// Columns of the list: the name, what the session is doing, the first message, how many messages and when it was last used
var sessionColumns = []render.Column{{Title: "Session"}, {}, {Title: "First message", Flex: 1, Whole: true}, {Title: "Messages", Right: true},
	{Title: "Last used", Right: true}}

func (b *browser) open(filter string) tea.Cmd {
	kit := b.desk.kit
	t := kit.Env.Theme
	// The screen's watch of the store, its look at the open sessions and its reads end as it closes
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
		Search:  "Search sessions",
		Columns: sessionColumns,
		Yield:   []int{3, 4},
		// Made again only once the sessions were read again, a chat here shows another session, the look changed or the day turned, with
		// what each row says the session does; the details said of the rows before are forgotten then
		Rows: func() [][]string {
			t := kit.Env.Theme
			return b.memo.of(strconv.Itoa(b.version)+b.showing()+dayLook(t), func() [][]string {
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
			return tui.Waiting(b.loaded, nil, "No sessions yet. "+kit.Env.Keys.Display("agent.sessions.new")+" opens a new chat.")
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
			"hub.rename":              func(_ *cards.List, i int) tea.Cmd { return b.rename(b.rows[i]) },
			"hub.edit":                func(_ *cards.List, i int) tea.Cmd { return b.rename(b.rows[i]) },
			"hub.remove":              func(_ *cards.List, i int) tea.Cmd { return b.remove(b.rows[i]) },
			"hub.refresh":             func(*cards.List, int) tea.Cmd { return b.reread() },
			"agent.sessions.beside":   func(_ *cards.List, i int) tea.Cmd { return b.beside(b.rows[i].session) },
			"agent.sessions.space":    func(_ *cards.List, i int) tea.Cmd { return b.space(b.rows[i].session) },
			"agent.sessions.pin":      func(_ *cards.List, i int) tea.Cmd { return b.pin(b.rows[i]) },
			"agent.sessions.archive":  func(_ *cards.List, i int) tea.Cmd { return b.archive(b.rows[i]) },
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
	b.hub.OnClose(func() tea.Cmd {
		stop()
		return nil
	})
	return tea.Batch(kit.WM.ShowOverlay(b.hub), b.load(), b.watch(ctx), b.tick(ctx))
}

// Button that shows the archived sessions too, or hides them again
func (b *browser) archivedHint() wm.Hint {
	if b.archived {
		return wm.Hint{Action: "agent.sessions.archived", Label: "hide archived"}
	}
	return wm.Hint{Action: "agent.sessions.archived"}
}

// Buttons for a session, most used first: open it, open it beside this chat, rename it, close or delete it, and everything else behind more.
// A session a chat shows is neither opened beside nor closed nor deleted from here, so pinning takes a place of those
func (b *browser) hints(row listing) []wm.Hint {
	shown := b.desk.shows(row.session.GetId()) != nil
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	if shown {
		hints[0].Label = "go to chat"
	} else {
		hints = append(hints, wm.Hint{Action: "agent.sessions.beside"})
	}
	hints = append(hints, wm.Hint{Action: "hub.rename"})
	switch {
	case shown:
		hints = append(hints, b.pinHint(row))
	case row.live != nil:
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
		shown := b.desk.shows(session.GetId()) != nil
		title = b.name(r)
		const own = "This session"
		open := deed{"Open in this chat", own, "hub.use", "open", func() tea.Cmd { return b.use(session) }}
		if shown {
			open.title, open.verb = "Go to the chat that shows it", "go to chat"
		}
		deeds = append(deeds, open)
		if !shown {
			deeds = append(deeds,
				deed{"Open in a new chat beside this one", own, "agent.sessions.beside", "open", func() tea.Cmd { return b.beside(session) }},
				deed{"Open in a new space", own, "agent.sessions.space", "open", func() tea.Cmd { return b.space(session) }})
		}
		deeds = append(deeds, deed{"Rename", own, "hub.rename", "rename", func() tea.Cmd { return b.rename(r) }})
		pin := deed{"Pin to the top of the list", own, "agent.sessions.pin", "pin", func() tea.Cmd { return b.pin(r) }}
		if session.GetPinned() {
			pin.title, pin.verb = "Unpin", "unpin"
		}
		archive := deed{"Archive", own, "agent.sessions.archive", "archive", func() tea.Cmd { return b.archive(r) }}
		if session.GetArchived() {
			archive.title, archive.verb = "Bring back from the archive", "bring back"
		}
		deeds = append(deeds, pin, archive, deed{"Save to a file", own, "agent.sessions.export", "save", func() tea.Cmd { return b.export(r) }})
		switch {
		case shown:
		case r.live != nil:
			deeds = append(deeds, deed{"Close, keeping it in your sessions", own, "hub.remove", "close", func() tea.Cmd { return b.remove(r) }})
		default:
			deeds = append(deeds, deed{"Delete", own, "hub.remove", "delete", func() tea.Cmd { return b.remove(r) }})
		}
	}
	const all = "All sessions"
	shows := deed{"Show archived sessions too", all, "agent.sessions.archived", "show", b.showArchived}
	if b.archived {
		shows.title, shows.verb = "Hide archived sessions", "hide"
	}
	deeds = append(deeds, deed{"Open a new chat", all, "agent.sessions.new", "open", b.fresh}, shows,
		deed{"Delete sessions you have not used for a while", all, "agent.sessions.prune", "choose", b.prune},
		deed{"Read the list again", all, "hub.refresh", "read again", b.reread})
	return showDeeds(b.desk.kit, b.hub, title, "Everything you can do here. The key beside each one does it straight from the list.", deeds)
}

// Opens a new chat in place of the screen
func (b *browser) fresh() tea.Cmd { return b.leave(b.desk.kit.WM.OpenHere(b.desk.start(nil, ""))) }

// Lists the archived sessions too, or hides them again
func (b *browser) showArchived() tea.Cmd {
	b.archived = !b.archived
	return b.reread()
}

// Shows the session the id names in the window the screen was opened from, else lists the sessions the words match: one of the profile
// the screen names, else of the profile of that chat, else of the window's. The screen shows at once, listing what the words match, and
// says it looks for the session until it knows
func (b *browser) resume(id string) tea.Cmd {
	kit := b.desk.kit
	named := b.profile
	on := cmp.Or(named, b.from.on())
	shown := b.open(id)
	b.hub.Busy("Looking for the session…")
	return tea.Batch(shown, tui.Async(func() func() tea.Cmd {
		response, err := b.desk.sessions.Resolve(kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true, Profile: on})
		if err != nil && named == "" {
			response, err = b.desk.sessions.Resolve(kit.Env.Ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true})
		}
		return func() tea.Cmd {
			if b.hub.Waiting() {
				b.hub.Quiet()
			}
			// The screen closed meanwhile, or no session matched, which leaves the sessions the words match listed
			if err != nil || !b.hub.Shown() {
				return nil
			}
			return b.use(response.GetSession())
		}
	}))
}

// What a session is doing in a few words: shown in the chat the screen came from or in another, waiting for an answer, working, or kept
// open by the server; then whether it is pinned or archived. Nothing for one that is only stored
func (b *browser) state(row listing) string {
	var words []string
	switch shown := b.desk.shows(row.session.GetId()); {
	case shown != nil && shown == b.from:
		words = append(words, "in this chat")
	case shown != nil:
		words = append(words, "in another chat")
	case row.live != nil && row.live.GetWaiting():
		words = append(words, "waiting for you")
	case row.live != nil && row.live.GetBusy():
		words = append(words, "working")
	case row.live != nil:
		words = append(words, "open")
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
		return "this app"
	case "cli":
		return "the command line"
	case "cron":
		return "a scheduled job"
	case "subagent":
		return "a subagent"
	}
	return strs.Capital(source)
}

// Lines under the list about the session of row i beyond what its row says: its first message and how many messages it has where the row
// has no room for them, why it was archived or that it is only stored, then its model, profile, origin and folder, its tool calls, when it
// was used and what it cost, and last the id that /resume takes
func (b *browser) detail(i int) []string {
	t := b.desk.kit.Env.Theme
	row := b.rows[i]
	s := row.session
	var lines []string
	if preview := strs.Line(s.GetPreview()); preview != "" && !b.list.Shows(2) {
		lines = append(lines, "Started with: "+preview)
	}
	switch {
	case s.GetAutoArchived():
		lines = append(lines, "It was archived because it was not used for a while.")
	case i < len(b.states) && b.states[i] == "":
		lines = append(lines, "Kept in your sessions.")
	}
	var facts []string
	if model := strings.TrimPrefix(s.GetProvider()+"/"+s.GetModel(), "/"); s.GetModel() != "" {
		facts = append(facts, "Model: "+model)
	}
	if s.GetProfile() != "" {
		facts = append(facts, "Profile: "+s.GetProfile())
	}
	if from := origin(s.GetSource()); from != "" {
		facts = append(facts, "Started from "+from)
	}
	if from := s.GetDelegatedFrom(); from != "" {
		facts = append(facts, "Delegated by the session "+from)
	}
	if row.live != nil && row.live.GetWatchers() > 1 {
		facts = append(facts, "Open in "+strs.Count(int(row.live.GetWatchers()), "window"))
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
	b.hub.Busy("Reading your sessions…")
	b.noted = true
	return b.load()
}

// Reads the sessions the server holds open and the stored ones, open first then by when they were active, the cursor kept on its session;
// the read asked for meanwhile follows once the spacing since this one started passed
func (b *browser) read() tea.Cmd {
	ctx, archived, started := b.ctx, b.archived, time.Now()
	// Sessions the chats here show and those this window left open, read on the app's loop rather than while the lists load. Of the open
	// sessions the stored list leaves out only these are listed, as the ones other windows and profiles keep open are theirs. Each is read
	// on the profile it runs on
	var showing []string
	on := map[string]string{}
	for _, c := range b.desk.chats {
		if c.id != "" && !slices.Contains(showing, c.id) {
			showing, on[c.id] = append(showing, c.id), c.on()
		}
	}
	for id, held := range b.desk.left {
		if !slices.Contains(showing, id) {
			showing, on[id] = append(showing, id), held.profile
		}
	}
	// Open sessions of the window's profile and of the one the screen lists, which the stored list holds, and of each other profile those
	// sessions run on
	profiles, listed := b.desk.running(), b.profile
	if listed != "" && !slices.Contains(profiles, listed) {
		profiles = append(profiles, listed)
	}
	return tui.Async(func() func() tea.Cmd {
		live, _, liveErr := b.desk.live(profiles)
		stored, err := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Limit: sessionLimit, IncludeArchived: archived,
			Profile: listed}})
		rows := []listing{}
		seen := map[string]bool{}
		open := map[string]*agentv1.LiveSession{}
		for _, session := range live {
			open[session.GetSessionId()] = session
		}
		for _, session := range stored.GetSessions() {
			seen[session.GetId()] = true
			rows = append(rows, listing{session: session, live: open[session.GetId()]})
		}
		// The sessions of this window that the stored list left out, empty ones among them, read by their ids in one list a profile: the
		// sessions alone, never their messages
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
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true, IncludeOpen: true, IncludePinned: true}})
			if failed != nil {
				continue
			}
			for _, session := range got.GetSessions() {
				if id := session.GetId(); !seen[id] {
					seen[id] = true
					rows = append(rows, listing{session: session, live: open[id]})
				}
			}
		}
		// What a search reads of each and its folder as the detail names it, made here once rather than on the loop as rows are drawn
		for i := range rows {
			s := rows[i].session
			rows[i].words = s.GetId() + " " + s.GetDirectory() + " " + s.GetModel()
			if s.GetDirectory() != "" {
				rows[i].folder = fsx.Tilde(s.GetDirectory())
			}
		}
		slices.SortStableFunc(rows, func(x, y listing) int {
			return cmp.Or(compareTrue(!x.session.GetArchived(), !y.session.GetArchived()), compareTrue(x.session.GetPinned(), y.session.GetPinned()),
				compareTrue(x.live != nil, y.live != nil), -compareTime(activity(x.session), activity(y.session)))
		})
		return func() tea.Cmd {
			if ctx.Err() != nil {
				b.reading, b.again = false, false
				return nil
			}
			cmd := b.take(rows, archived, err, liveErr)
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
func (b *browser) take(rows []listing, archived bool, err, liveErr error) tea.Cmd {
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
	switch {
	case liveErr != nil:
		b.err = liveErr
	case err != nil && len(rows) == 0:
		b.err = err
	default:
		b.err = nil
	}
	b.list.Refresh()
	for i, row := range b.rows {
		if row.session.GetId() == selected {
			b.list.Select(i)
		}
	}
	switch {
	case err != nil && len(rows) > 0:
		return b.hub.Fail("Your stored sessions could not be read, so only the open ones are listed. " + tui.Reason(err))
	case liveErr != nil && len(rows) > 0:
		return b.hub.Fail("Which sessions are open could not be read. " + tui.Reason(liveErr))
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

// Reloads on a beat, often while a session works, so what the open sessions do stays current
func (b *browser) tick(ctx context.Context) tea.Cmd {
	wait := pollIdle
	if slices.ContainsFunc(b.rows, func(row listing) bool { return row.live.GetBusy() }) {
		wait = pollBusy
	}
	// The wait coming to its end changes nothing that shows, so nothing is drawn again for it
	return tui.After(ctx, wait, func() tea.Cmd { return tea.Batch(b.load(), b.tick(ctx)) })
}

// Shows the session in the window the screen was opened from, or focuses the window that shows it; in a new window when none was
func (b *browser) use(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	if shown := b.desk.shows(session.GetId()); shown != nil {
		return b.leave(kit.WM.Focus(shown))
	}
	if b.from != nil && kit.WM.Has(b.from.Key()) {
		return b.leave(tea.Batch(b.from.switchTo(session), kit.WM.Focus(b.from)))
	}
	return b.leave(b.desk.open(session))
}

func (b *browser) beside(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	if shown := b.desk.shows(session.GetId()); shown != nil {
		return b.leave(kit.WM.Focus(shown))
	}
	return b.leave(kit.WM.OpenHere(b.desk.start(session, "")))
}

// Opens the session in a new space of its own
func (b *browser) space(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	if shown := b.desk.shows(session.GetId()); shown != nil {
		return b.leave(kit.WM.Focus(shown))
	}
	c := b.desk.start(session, "")
	space, cmd := kit.WM.AddWorkspace(c.Key(), c)
	return b.leave(tea.Batch(cmd, kit.WM.Switch(kit.WM.IndexOf(space)), kit.WM.Focus(c)))
}

func (b *browser) rename(row listing) tea.Cmd {
	kit := b.desk.kit
	name := b.name(row)
	session := row.session
	field := cards.Field{Label: "Title", Value: session.GetTitle(), Help: "The name the session is listed by and its chat shows, such as Fix the login bug."}
	return kit.Ask(b.hub, "Rename "+name, field, "Rename", func(title string) tea.Cmd {
		if title == "" || title == session.GetTitle() {
			return nil
		}
		b.hub.Busy("Renaming " + name + "…")
		return tui.Call(b.hub, func() (*sessionsv1.RenameResponse, error) {
			return b.desk.sessions.Rename(kit.Env.Ctx, &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile()})
		}, func(response *sessionsv1.RenameResponse) tea.Cmd {
			stored := cmp.Or(response.GetTitle(), title)
			if c := b.desk.shows(session.GetId()); c != nil {
				c.title = stored
			}
			return tea.Batch(b.hub.Done(name+" is now called "+stored+"."), b.load())
		})
	})
}

func (b *browser) pin(row listing) tea.Cmd {
	kit := b.desk.kit
	pinned := !row.session.GetPinned()
	if pinned {
		b.hub.Busy("Pinning " + b.name(row) + "…")
	} else {
		b.hub.Busy("Unpinning " + b.name(row) + "…")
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
	kit := b.desk.kit
	archived := !row.session.GetArchived()
	if archived && b.desk.shows(row.session.GetId()) != nil {
		return b.hub.Fail(b.name(row) + " is open in a chat. Close that chat first, then archive the session.")
	}
	if archived {
		b.hub.Busy("Archiving " + b.name(row) + "…")
	} else {
		b.hub.Busy("Bringing " + b.name(row) + " back from the archive…")
	}
	return tui.Call(b.hub, func() (*sessionsv1.MarkResponse, error) {
		return b.desk.sessions.Mark(kit.Env.Ctx, &sessionsv1.MarkRequest{Id: row.session.GetId(), Archived: &archived,
			Profile: row.session.GetProfile()})
	}, func(*sessionsv1.MarkResponse) tea.Cmd {
		done := b.name(row) + " is now archived."
		if !b.archived {
			done += " " + kit.Env.Keys.Display("agent.sessions.archived") + " shows archived sessions."
		}
		if !archived {
			done = b.name(row) + " is back from the archive."
		}
		return tea.Batch(b.hub.Done(done), b.load())
	})
}

// Closes a session the server holds open, which stays stored, or deletes a stored one, after a yes; never one a chat shows
func (b *browser) remove(row listing) tea.Cmd {
	kit := b.desk.kit
	name, id, on := b.name(row), row.session.GetId(), row.session.GetProfile()
	if b.desk.shows(id) != nil {
		return b.hub.Fail(name + " is open in a chat. Close that chat first.")
	}
	if row.live != nil {
		b.list.Confirm(cards.Question{Text: "Close " + name + "? It stops running in the background and stays in your sessions.", Verb: "Close"}, func() tea.Cmd {
			b.hub.Busy("Closing " + name + "…")
			return tui.Call(b.hub, func() (*agentv1.ShutResponse, error) {
				return b.desk.agents.Shut(kit.Env.Ctx, &agentv1.ShutRequest{SessionId: id, Profile: on})
			}, func(*agentv1.ShutResponse) tea.Cmd { return tea.Batch(b.hub.Done(name+" is now closed."), b.load()) })
		})
		return nil
	}
	b.list.Confirm(cards.Question{Text: "Delete " + name + "? Its messages are gone for good.", Verb: "Delete", Deletes: true}, func() tea.Cmd {
		b.hub.Busy("Deleting " + name + "…")
		return tui.Call(b.hub, func() (*sessionsv1.DeleteResponse, error) {
			return b.desk.sessions.Delete(kit.Env.Ctx, &sessionsv1.DeleteRequest{Id: id, Profile: on})
		}, func(*sessionsv1.DeleteResponse) tea.Cmd { return tea.Batch(b.hub.Done("Deleted "+name+"."), b.load()) })
	})
	return nil
}

// Kinds of file the sessions screen saves a session as, the formats Export in /storage writes
var saveFormats = []tui.Choice{
	{ID: export.FormatMD, Title: "Markdown", Detail: "The messages as text you can read, which checks itself"},
	{ID: export.FormatJSONL, Title: "JSONL", Detail: "Every message with all its details, a backup icebath can bring back"},
	{ID: export.FormatHTML, Title: "HTML", Detail: "One page to open in a browser"},
	{ID: export.FormatQMD, Title: "Quarto", Detail: "Markdown for Quarto"},
	{ID: export.FormatTrace, Title: "Trace", Detail: "The Claude Code format of the Hugging Face trace viewer"},
	{ID: export.FormatTrajectory, Title: "Trajectory", Detail: "The ShareGPT turns training tools read"},
}

// Saves the session to a file in steps, by the rules /save follows, once the server named the exports folder of its profile: the kind of
// file, whether its secrets are hidden, then where it goes
func (b *browser) export(row listing) tea.Cmd {
	kit := b.desk.kit
	name, id, on := b.name(row), row.session.GetId(), row.session.GetProfile()
	b.hub.Busy("Looking for the exports folder…")
	return tui.Call(b.hub, func() (string, error) { return b.desk.exports(kit.Env.Ctx, on), nil }, func(folder string) tea.Cmd {
		b.hub.Quiet()
		flow := kit.Flow(b.hub, "Save to a file")
		secrets := []tui.Choice{
			{ID: "hide", Title: "Hide them", Detail: "API keys and other secrets are replaced with a mark"},
			{ID: "keep", Title: "Keep them", Detail: "The file holds them as they are"},
		}
		file := cards.Field{ID: "file", Label: "File", Help: "A file name or a path, such as notes.md. A name alone goes in the folder of the session, " +
			"else the folder the app works in.\nLeft empty, icebath names the file and puts it in " + folder + "."}
		return flow.Pick("Which kind of file should "+name+" be saved as?", saveFormats, "", func(format tui.Choice) tea.Cmd {
			return flow.Pick("What becomes of the API keys and other secrets in it?", secrets, "", func(secret tui.Choice) tea.Cmd {
				return flow.Ask("Where should the file go?", []cards.Field{file}, "Save", func(values map[string]string) tea.Cmd {
					var workDir string
					if kit.Env.WorkDir != nil {
						workDir = kit.Env.WorkDir()
					}
					b.hub.Busy("Saving " + name + " to a file…")
					return tui.Call(b.hub, func() ([]saveLine, error) {
						return b.desk.save(kit.Env.Ctx, on, id, format.ID, values["file"], workDir, secret.ID == "hide")
					}, func(lines []saveLine) tea.Cmd {
						said, bad := joined(lines)
						if bad {
							return tea.Batch(flow.End(), b.hub.Fail(said))
						}
						return tea.Batch(flow.End(), b.hub.Done(cmp.Or(said, "Saved "+name+".")))
					})
				})
			})
		})
	})
}

// Which sessions a cleanup may delete: the choice that names them, the filter that picks them and what a question calls one of them
type cleanup struct {
	choice           tui.Choice
	archived, pinned bool
	which            string
}

var cleanups = []cleanup{
	{tui.Choice{ID: "unpinned", Title: "Sessions not pinned", Detail: "Pinned sessions stay"}, false, false, "session"},
	{tui.Choice{ID: "archived", Title: "Archived, not pinned", Detail: "Only sessions you archived, and pinned ones stay"}, true, false, "archived session"},
	{tui.Choice{ID: "all", Title: "Every session", Detail: "Pinned sessions go too"}, false, true, "session"},
	{tui.Choice{ID: "archived.all", Title: "Every archived session", Detail: "Only sessions you archived, pinned ones too"}, true, true, "archived session"},
}

// Deletes stored sessions not used for a number of days, in steps: which sessions may go, then how many days, starting from the days
// Session storage sets for deleting old sessions; asks before it deletes, saying how many go. Sessions a chat or the server holds open
// always stay
func (b *browser) prune() tea.Cmd {
	kit := b.desk.kit
	named := b.profile
	b.hub.Busy("Reading how long your sessions are kept…")
	// The sessions of every profile are kept in one store, which deletes by the setting of the profile in use, read as it is used: days
	// written as ${NAME} are the days its variable holds
	return tui.Call(b.hub, func() (string, error) {
		return app.Used(kit.Env.Ctx, b.desk.settings, sessionsconfig.RetentionDays, named)
	}, func(value string) tea.Cmd {
		b.hub.Quiet()
		kept, _ := wholeDays(value)
		flow := kit.Flow(b.hub, "Delete old sessions")
		choices := make([]tui.Choice, len(cleanups))
		for i, c := range cleanups {
			choices[i] = c.choice
		}
		return flow.Pick("Which sessions may go? Sessions that are open always stay.", choices, "", func(choice tui.Choice) tea.Cmd {
			for _, c := range cleanups {
				if c.choice.ID == choice.ID {
					return b.age(flow, c, kept)
				}
			}
			return nil
		})
	})
}

// Whole days a setting of a length of time counted in days holds, false when its value reads as none
func wholeDays(value string) (int, bool) {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil || decoded == nil {
		return 0, false
	}
	length, ok := config.Length(decoded, 24*time.Hour)
	return int(length / (24 * time.Hour)), ok
}

// Asks how long the sessions must have sat unused, starting from the days Session storage sets, then counts those that would go and asks
// before it deletes them
func (b *browser) age(flow *tui.Flow, c cleanup, kept int) tea.Cmd {
	kit := b.desk.kit
	// Session storage set to delete every ended session names no days to start from
	help := "Days since a session was last used, such as 30. It starts at the days Session storage sets for deleting old sessions."
	if kept < 1 {
		kept, help = 30, "Days since a session was last used, such as 30."
	}
	field := cards.Field{ID: "days", Label: "Not used for", Kind: cards.FieldNumber, Value: strconv.Itoa(kept), Help: help,
		Check: func(value string) string {
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err != nil || n < 1 {
				return "Type a whole number of days, such as 30."
			}
			return ""
		}}
	return flow.Ask("How long since they were last used?", []cards.Field{field}, "Delete", func(values map[string]string) tea.Cmd {
		days, _ := strconv.Atoi(strings.TrimSpace(values["days"]))
		// Sessions a chat or the server holds open are not ended, which pruning never deletes
		filter := &sessionsv1.Filter{ActiveBefore: timestamppb.New(time.Now().Add(-time.Duration(days) * 24 * time.Hour)),
			IncludePinned: c.pinned, OnlyArchived: c.archived, IncludeArchived: true, Profile: b.profile}
		b.hub.Busy("Counting the sessions that would go…")
		return tui.Call(b.hub, func() (*sessionsv1.PruneResponse, error) {
			return b.desk.sessions.Prune(kit.Env.Ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
		}, func(found *sessionsv1.PruneResponse) tea.Cmd {
			b.hub.Quiet()
			old := " not used for " + strs.Count(days, "day")
			switch n := int(found.GetDeleted()); n {
			case 0:
				return tea.Batch(flow.End(), b.hub.Say("No "+c.which+" is that old, so nothing was deleted.", cards.NoteInfo))
			case 1:
				b.list.Confirm(cards.Question{Text: "Delete 1 " + c.which + old + "? Its messages are gone for good.", Verb: "Delete", Deletes: true},
					func() tea.Cmd { return b.cut(filter) })
			default:
				b.list.Confirm(cards.Question{Text: "Delete " + strs.Count(n, c.which) + old + "? Their messages are gone for good.", Verb: "Delete",
					Deletes: true}, func() tea.Cmd { return b.cut(filter) })
			}
			return flow.End()
		})
	})
}

// Deletes the sessions the filter picks and says how many went
func (b *browser) cut(filter *sessionsv1.Filter) tea.Cmd {
	b.hub.Busy("Deleting old sessions…")
	return tui.Call(b.hub, func() (*sessionsv1.PruneResponse, error) {
		return b.desk.sessions.Prune(b.desk.kit.Env.Ctx, &sessionsv1.PruneRequest{Filter: filter})
	}, func(response *sessionsv1.PruneResponse) tea.Cmd {
		if response.GetDeleted() == 0 {
			return tea.Batch(b.hub.Done("No session was that old any more, so nothing was deleted."), b.load())
		}
		return tea.Batch(b.hub.Done("Deleted "+strs.Count(int(response.GetDeleted()), "session")+"."), b.load())
	})
}

// One thing a screen does, as a row of the view that lists all it does: its words, the heading it is listed under, the keymap action whose
// key does it straight from the screen, the word on its button, and what it does
type deed struct {
	title, group, action, verb string
	run                        func() tea.Cmd
}

// View over the hub of everything a screen does, under headings, each row with the key that does it straight from the screen; enter does
// the highlighted one, the view closing first
func showDeeds(kit *tui.Kit, hub *cards.Hub, title, intro string, deeds []deed) tea.Cmd {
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
		Search:  "Search what you can do",
		Intro:   func() []string { return []string{intro} },
		Columns: []render.Column{{}, {Right: true}},
		Rows: func() [][]string {
			rows := make([][]string, len(deeds))
			for i, d := range deeds {
				rows[i] = []string{d.title, render.Dim(kit.Env.Keys.Display(d.action), t)}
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
