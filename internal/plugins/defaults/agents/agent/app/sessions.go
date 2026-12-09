package app

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const sessionsContext = "agent.sessions"

// Sessions each list of the screen reads, at most
const sessionLimit = 200

// Least time between the starts of two session reads, so a store that changes fast while a session works is read at most twice a second
const sessionsSpacing = 500 * time.Millisecond

var sessionsKeys = []keys.Action{
	// Most of these actions have no default key, because a dialog gives their buttons number keys and More lists every action. The
	// list's text keys leave ctrl+t free for clone.
	{ID: "agent.sessions.beside", Context: sessionsContext, Label: "open beside", Doc: "Open the session in a new window beside this one"},
	{ID: "agent.sessions.space", Context: sessionsContext, Label: "new space", Doc: "Open the session in a new space"},
	{ID: "agent.sessions.clone", Context: sessionsContext, Label: "clone", Doc: "Clone the session into a new session in this terminal", Default: []string{"ctrl+t"}},
	{ID: "agent.sessions.pin", Context: sessionsContext, Label: "pin", Doc: "Pin the session, or unpin it"},
	{ID: "agent.sessions.archive", Context: sessionsContext, Label: "archive", Doc: "Archive the session, or restore it"},
	{ID: "agent.sessions.archived", Context: sessionsContext, Label: "filter", Doc: "Cycle session filter: All, Active, Archived"},
	{ID: "agent.sessions.export", Context: sessionsContext, Label: "export", Doc: "Save the session to a file"},
	{ID: "agent.sessions.prune", Context: sessionsContext, Label: "delete old", Doc: "Delete sessions you have not used for a while"},
	{ID: "agent.sessions.new", Context: sessionsContext, Label: "new session", Doc: "Start a new session"},
	{ID: "agent.sessions.more", Context: sessionsContext, Label: "more", Doc: "Show all session and list actions", Default: []string{"ctrl+o"}},
}

type sessionScope int

const (
	scopeAll sessionScope = iota
	scopeActive
	scopeArchived
)

// A session the screen lists, with its search words, folder path, tree depth, parent name, and its window while it is an unsaved draft
type listing struct {
	session    *sessionsv1.Session
	words      string
	folder     string
	depth      int
	parentName string
	draft      *chat
}

// Screen that lists every session in a profile, both those a process runs and those only stored
type browser struct {
	desk *desk
	// Chat window in focus when the screen opened. A session picked in the list replaces it only while it is empty
	from *chat
	hub  *cards.Hub
	list *cards.List
	rows []listing
	// Profile to list, the terminal's profile when empty
	profile string
	scope   sessionScope
	loaded  bool
	err     error
	// failing reports whether the last read failed, so a failure raises its toast once, when the read before it went well or the user asked
	failing bool
	// Count that moves each time the sessions are read again, and the rows as last made of them
	version int
	memo    rowsMemo
	// For each row as last made: the words saying what its session is doing, and the detail lines last worked out for it
	states  []string
	details []sessionDetail
	// Ends when the screen closes, which stops the store watch and any running reads
	ctx context.Context
	// A session read runs, and another was asked for meanwhile, which follows it once the spacing between reads passed
	reading, again bool
	// The note under the list says the sessions are being read again at the user's asking, until that read is in
	noted bool
}

// Detail lines last made for a row, and whether the list showed the first message and the message count when they were made. The lines
// show those two where the row does not
type sessionDetail struct {
	ok, preview, count bool
	lines              []string
}

// name returns what a session is called in its row, a note or a question, the same everywhere in this terminal (desk.nameFor).
func (b *browser) name(row listing) string {
	if row.draft != nil {
		return row.draft.Title()
	}
	return b.desk.nameFor(row.session.GetId(), row.session.GetTitle(), row.session.GetPreview())
}

// titled returns what a session is called in its row (name), dim while the session has no title, and indented when nested under a parent.
func (b *browser) titled(row listing) string {
	name := b.name(row)
	if safeLine(row.session.GetTitle()) == "" && b.desk.showing(row.session.GetId()) == nil {
		name = render.Dim(name, b.desk.kit.Env.Theme)
	}
	if row.depth > 0 {
		prefix := strings.Repeat("  ", row.depth-1) + "↳ "
		return render.Dim(prefix, b.desk.kit.Env.Theme) + name
	}
	return name
}

// Live state the answering server reports for the session while it runs it, nil while it does not
func (b *browser) live(row listing) *agentv1.LiveSession {
	return b.desk.registry.of(row.session.GetId())
}

// Whether this terminal may write the session: no live process runs it, or the server that answers runs it for this terminal
func (b *browser) writable(row listing) bool { return row.draft != nil || b.runBy(row) == "" }

// Who runs the session when this terminal may not write it, empty when this terminal may write it
func (b *browser) runBy(row listing) string {
	if row.draft != nil {
		return ""
	}
	return b.desk.runByOf(row.session.GetId(), row.session.GetOwner())
}

// Whether the server runs the session for this terminal now, which a close stops
func (b *browser) running(row listing) bool {
	live := b.live(row)
	return live != nil && live.GetMine()
}

// projectCell returns the project or folder cell of a session's row: the project the server names, otherwise the last element of the
// stored folder. Both are stored text, so each goes through safeLine.
func projectCell(s *sessionsv1.Session, live *agentv1.LiveSession) string {
	if p := safeLine(live.GetProject()); p != "" {
		return p
	}
	dir := cmp.Or(s.GetGitRoot(), s.GetDirectory(), live.GetDirectory())
	base := filepath.Base(strings.TrimSpace(dir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return safeLine(base)
}

// List columns: the name, project/folder, what the session is doing, the first message, how many messages and when it was last used
var sessionColumns = []render.Column{{Title: "Session"}, {Title: "Project", Rank: -4}, {}, {Title: "First message", Flex: 1, Rank: -3},
	{Title: "Messages", Right: true, Rank: -2}, {Title: "Last used", Right: true, Rank: -1}}

func (b *browser) open(filter string) tea.Cmd {
	kit := b.desk.kit
	t := kit.Env.Theme
	if strings.EqualFold(strings.TrimSpace(filter), "active") {
		b.scope = scopeActive
		filter = ""
	}
	// The screen's store watch and its reads end when it closes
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
		Columns: sessionColumns,
		// Made again only once the sessions were read again, what the server runs changed, a window opened or closed here, the look changed
		// or the day turned. The detail lines made for the rows before are dropped then
		Rows: func() [][]string {
			t := kit.Env.Theme
			key := strconv.Itoa(b.version) + ":" + strconv.FormatUint(b.desk.registry.version, 10) + ":" + strconv.Itoa(b.desk.windows) + dayLook(t)
			return b.memo.of(key, func() [][]string {
				rows := make([][]string, len(b.rows))
				b.states, b.details = make([]string, len(b.rows)), make([]sessionDetail, len(b.rows))
				for i, row := range b.rows {
					b.states[i] = b.state(row)
					proj := projectCell(row.session, b.live(row))
					cells := []string{b.titled(row), render.Dim(proj, t), render.Dim(b.states[i], t),
						render.Dim(safeLine(row.session.GetPreview()), t), "", render.Dim(when(row.session), t)}
					if n := row.session.GetMessages(); n > 0 {
						cells[4] = render.Dim(strconv.FormatInt(n, 10), t)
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
		// The list asks every row for its lines to size the pane, so each row's lines are made once until the rows or shown columns change
		Detail: func(i int) []string {
			if i < 0 || i >= len(b.rows) || i >= len(b.details) {
				return nil
			}
			preview, count := b.list.Shows(3), b.list.Shows(4)
			if d := b.details[i]; d.ok && d.preview == preview && d.count == count {
				return d.lines
			}
			lines := b.detail(i)
			b.details[i] = sessionDetail{ok: true, preview: preview, count: count, lines: lines}
			return lines
		},
		Status: func() string {
			switch b.scope {
			case scopeActive:
				return "Active in this terminal"
			case scopeArchived:
				return "Archived sessions"
			}
			return ""
		},
		Empty: func() string { return tui.Waiting(b.loaded, b.err, "No sessions yet.") },
		Free: map[string]bool{"hub.refresh": true, "agent.sessions.new": true, "agent.sessions.archived": true, "agent.sessions.prune": true,
			"agent.sessions.more": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return []wm.Hint{{Action: "agent.sessions.new"}, b.archivedHint(), {Action: "agent.sessions.prune"}, {Action: "agent.sessions.more"}}
			}
			return b.hints(b.rows[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":                 func(_ *cards.List, i int) tea.Cmd { return b.openRow(b.rows[i]) },
			"agent.sessions.new":      func(*cards.List, int) tea.Cmd { return b.fresh() },
			"hub.rename":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.edit":                func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.remove":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.remove) },
			"hub.refresh":             func(*cards.List, int) tea.Cmd { return b.reread() },
			"agent.sessions.beside":   func(_ *cards.List, i int) tea.Cmd { return b.besideRow(b.rows[i]) },
			"agent.sessions.space":    func(_ *cards.List, i int) tea.Cmd { return b.spaceRow(b.rows[i]) },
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

// Button that cycles All -> Active -> Archived -> All
func (b *browser) archivedHint() wm.Hint {
	switch b.scope {
	case scopeAll:
		return wm.Hint{Action: "agent.sessions.archived", Label: "active"}
	case scopeActive:
		return wm.Hint{Action: "agent.sessions.archived", Label: "archived"}
	}
	return wm.Hint{Action: "agent.sessions.archived", Label: "all"}
}

// Buttons for a session, most used first, with More last. A draft window is focused only. A session this terminal may not write is
// viewed or cloned only. A session a window here shows is focused, renamed or pinned. Any other is opened, opened beside, renamed,
// closed or deleted
func (b *browser) hints(row listing) []wm.Hint {
	if row.draft != nil {
		return []wm.Hint{{Action: "hub.use", Label: "focus"}, {Action: "agent.sessions.more"}}
	}
	shown := b.desk.showing(row.session.GetId()) != nil
	hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
	switch {
	case shown:
		hints[0].Label = "focus"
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

// Everything the screen does, with the highlighted session and with the list, in a separate view, each row with the key that does it
// straight from the list when its action has a key
func (b *browser) more(row *listing) tea.Cmd {
	var deeds []deed
	title := "Sessions"
	if row != nil {
		r := *row
		session := r.session
		title = b.name(r)
		const own = "This session"
		if r.draft != nil {
			deeds = append(deeds, deed{"Focus window", own, "hub.use", "focus", func() tea.Cmd { return b.openRow(r) }})
			if b.isBarEntry(r) {
				barDeed := deed{"Hide from top bar", own, "", "hide", func() tea.Cmd { return b.toggleBar(r) }}
				if b.isBarHidden(r) {
					barDeed.title, barDeed.verb = "Show on top bar", "show"
				}
				deeds = append(deeds, barDeed)
			}
		} else {
			shown := b.desk.showing(session.GetId()) != nil
			open := deed{"Open", own, "hub.use", "open", func() tea.Cmd { return b.openRow(r) }}
			switch {
			case shown:
				open.title, open.verb = "Focus window", "focus"
			case !b.writable(r):
				open.title, open.verb = "View session", "view"
			}
			deeds = append(deeds, open)
			if !shown {
				if b.from != nil && b.desk.kit.WM.Has(b.from.Key()) && b.writable(r) {
					deeds = append(deeds, deed{"Replace current window", own, "", "replace", func() tea.Cmd { return b.leave(b.desk.swap(b.from, session, "")) }})
				}
				deeds = append(deeds,
					deed{"Open in a new window beside this one", own, "agent.sessions.beside", "open", func() tea.Cmd { return b.beside(session) }},
					deed{"Open in a new space", own, "agent.sessions.space", "open", func() tea.Cmd { return b.space(session) }})
			}
			if b.isBarEntry(r) {
				barDeed := deed{"Hide from top bar", own, "", "hide", func() tea.Cmd { return b.toggleBar(r) }}
				if b.isBarHidden(r) {
					barDeed.title, barDeed.verb = "Show on top bar", "show"
				}
				deeds = append(deeds, barDeed)
			}
			deeds = append(deeds, deed{"Clone into a new session", own, "agent.sessions.clone", "clone", func() tea.Cmd { return b.clone(r) }},
				deed{"Export", own, "agent.sessions.export", "save", func() tea.Cmd { return b.export(r) }})
			if b.writable(r) {
				pin := deed{"Pin to the top of the list", own, "agent.sessions.pin", "pin", func() tea.Cmd { return b.pin(r) }}
				if session.GetPinned() {
					pin.title, pin.verb = "Unpin", "unpin"
				}
				archive := deed{"Archive", own, "agent.sessions.archive", "archive", func() tea.Cmd { return b.archive(r) }}
				if session.GetArchived() {
					archive.title, archive.verb = "Unarchive", "restore"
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
	}
	const all = "All sessions"
	shows := deed{"Show active sessions in this terminal", all, "agent.sessions.archived", "active", b.showArchived}
	switch b.scope {
	case scopeActive:
		shows = deed{"Show archived sessions", all, "agent.sessions.archived", "archived", b.showArchived}
	case scopeArchived:
		shows = deed{"Show all sessions", all, "agent.sessions.archived", "all", b.showArchived}
	}
	deeds = append(deeds, deed{"Start a new session", all, "agent.sessions.new", "start", b.fresh}, shows,
		deed{"Delete old sessions", all, "agent.sessions.prune", "choose", b.prune},
		deed{"Refresh list", all, "hub.refresh", "refresh", b.reread})
	return showDeeds(b.desk.kit, b.hub, title, deeds)
}

func (b *browser) isBarEntry(row listing) bool {
	if row.draft != nil {
		return true
	}
	id := row.session.GetId()
	return b.desk.showing(id) != nil || b.live(row) != nil || b.desk.kept[id] != nil
}

func (b *browser) isBarHidden(row listing) bool {
	id, conv := row.session.GetId(), row.session.GetConversationId()
	return b.desk.hidden[id] || (conv != "" && b.desk.hidden[conv])
}

func (b *browser) toggleBar(row listing) tea.Cmd {
	id, conv := row.session.GetId(), row.session.GetConversationId()
	if b.isBarHidden(row) {
		b.desk.unhide(id, conv)
	} else {
		if b.desk.hidden == nil {
			b.desk.hidden = map[string]bool{}
		}
		b.desk.hidden[id] = true
		if conv != "" {
			b.desk.hidden[conv] = true
		}
	}
	b.desk.restatus()
	b.version++
	b.list.Refresh()
	return b.desk.kit.WM.Touch(b.hub)
}

// Opens a new session window in place of the screen
func (b *browser) fresh() tea.Cmd {
	return b.leave(b.desk.kit.WM.OpenHere(b.desk.start(nil, b.profile)))
}

// Cycles All -> Active -> Archived -> All
func (b *browser) showArchived() tea.Cmd {
	b.scope = (b.scope + 1) % 3
	return b.reread()
}

// Runs a session change the user asked for while this terminal may write the session. For a session another terminal or the server runs,
// says who runs it
func (b *browser) writes(row listing, change func(row listing) tea.Cmd) tea.Cmd {
	if row.draft != nil {
		return nil
	}
	if said := b.runBy(row); said != "" {
		return b.hub.Fail(said + " Clone it to change it here.")
	}
	return change(row)
}

// A few words on what a session is doing: shown in the window the screen came from or in another, run by another terminal or the server,
// waiting for an answer, working, or running here. Then whether it is pinned or archived. An empty string when the session is only stored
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

// When a session was last active: the time today, otherwise the day
func when(s *sessionsv1.Session) string {
	at := s.GetUpdated()
	if at == nil {
		at = s.GetCreated()
	}
	if at == nil {
		return ""
	}
	return strs.When(at.AsTime())
}

// Where a session was started, in words: this app, the command line, a scheduled job, a subagent or the chat app with that name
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

// relationWith describes how a session came from another one, naming the parent when known.
func relationWith(kind, parent string) string {
	switch kind {
	case "continuation":
		if parent != "" {
			return "Continues " + parent
		}
		return "Continues an earlier session"
	case "branch":
		if parent != "" {
			return "Clone of " + parent
		}
		return "Clone of another session"
	case relationSubagent:
		if parent != "" {
			return "Subagent for " + parent
		}
		return "Subagent"
	case "fork":
		if parent != "" {
			return "Fork of " + parent
		}
		return "Fork of another session"
	case "spawned":
		if parent != "" {
			return "Spawned by " + parent
		}
		return "Spawned by another session"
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
	var previewBlock, stateBlock, meta []string
	if preview := safeLine(s.GetPreview()); preview != "" && !b.list.Shows(3) {
		previewBlock = []string{"Started with: " + preview}
	}
	switch said := b.runBy(row); {
	case said != "":
		stateBlock = []string{render.Warm(said+" Clone it to edit.", t)}
	case s.GetAutoArchived():
		stateBlock = []string{"Auto-archived after inactivity."}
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
	if from := relationWith(s.GetRelation(), row.parentName); from != "" {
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
	// The model, the account, the profile, the origin, the folder and the branch are stored with the session
	if len(facts) > 0 {
		meta = append(meta, render.Dim(safeLine(strings.Join(facts, " · ")), t))
	}
	var size []string
	if !b.list.Shows(4) && s.GetMessages() > 0 {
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
		meta = append(meta, render.Dim(strings.Join(size, " · "), t))
	}
	if row.draft == nil && s.GetId() != "" {
		meta = append(meta, render.Dim("ID: "+s.GetId(), t))
	}
	return render.Blocks(previewBlock, stateBlock, meta)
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

// Reads the sessions again at the user's asking, the note under the list saying so until that read is in
func (b *browser) reread() tea.Cmd {
	b.hub.Busy("Loading sessions...")
	b.noted = true
	return b.load()
}

// Reads the profile's stored sessions, active terminal sessions, subagent children, and parent titles, then lays them out in DFS family
// tree order.
func (b *browser) read() tea.Cmd {
	ctx, scope, started, listed := b.ctx, b.scope, time.Now(), b.profile
	var showing []string
	on := map[string]string{}
	var drafts []listing
	lineages := map[string]string{}
	for _, c := range b.desk.chats {
		if c.id == "" {
			dir := cmp.Or(c.folder, b.desk.kit.Env.WorkDir())
			drafts = append(drafts, listing{
				session: &sessionsv1.Session{
					Id:        c.Key(),
					Title:     c.Title(),
					Directory: dir,
					Profile:   c.on(),
					Created:   timestamppb.New(c.tookUp),
					Updated:   timestamppb.New(c.tookUp),
				},
				draft: c,
			})
			continue
		}
		if !slices.Contains(showing, c.id) {
			showing, on[c.id] = append(showing, c.id), c.on()
		}
		for _, old := range c.lineage {
			if old != "" {
				lineages[old] = c.id
			}
		}
	}
	mine := b.desk.mine()
	return tui.Async(func() func() tea.Cmd {
		var stored *sessionsv1.ListResponse
		var err error
		rows := []listing{}
		seen := map[string]bool{}
		if scope != scopeActive {
			stored, err = b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{
				Limit:           sessionLimit,
				IncludeArchived: scope == scopeArchived,
				IncludeChildren: true,
				Profile:         listed,
			}})
			for _, session := range stored.GetSessions() {
				if scope == scopeArchived && !session.GetArchived() {
					continue
				}
				seen[session.GetId()] = true
				rows = append(rows, listing{session: session})
			}
		}
		// Add active or open-window sessions missing from the stored query.
		missing := map[string][]string{}
		var profilesMissing []string
		addMissing := func(id, prof string) {
			if id == "" || seen[id] || strings.HasPrefix(id, "new:") {
				return
			}
			if _, known := missing[prof]; !known {
				profilesMissing = append(profilesMissing, prof)
			}
			if !slices.Contains(missing[prof], id) {
				missing[prof] = append(missing[prof], id)
			}
		}
		if scope != scopeArchived {
			for _, id := range showing {
				addMissing(id, on[id])
			}
			for _, m := range mine {
				if listed == "" || m.GetProfile() == listed {
					addMissing(m.GetSessionId(), m.GetProfile())
				}
			}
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
		// Include synthetic rows for live sessions or empty draft windows missing from the store.
		if scope != scopeArchived {
			for _, m := range mine {
				id := m.GetSessionId()
				if id == "" || seen[id] || strings.HasPrefix(id, "new:") {
					continue
				}
				if listed != "" && m.GetProfile() != listed {
					continue
				}
				seen[id] = true
				rows = append(rows, listing{session: &sessionsv1.Session{
					Id:             id,
					Title:          m.GetTitle(),
					Directory:      m.GetDirectory(),
					GitBranch:      m.GetGitBranch(),
					Profile:        m.GetProfile(),
					ParentId:       m.GetParentId(),
					Relation:       m.GetRelation(),
					ConversationId: m.GetConversationId(),
					Model:          m.GetModel(),
					Provider:       m.GetProviderTitle(),
					Created:        m.GetStarted(),
					Updated:        m.GetStarted(),
				}})
			}
			for _, d := range drafts {
				id := d.session.GetId()
				if !seen[id] && (listed == "" || d.session.GetProfile() == listed) {
					seen[id] = true
					rows = append(rows, d)
				}
			}
		}

		// Index all loaded sessions and resolve missing parent titles in one batch.
		byKey := map[string]int{}
		for i := range rows {
			s := rows[i].session
			byKey[s.GetId()] = i
			if conv := s.GetConversationId(); conv != "" {
				byKey[conv] = i
			}
		}
		for old, cur := range lineages {
			if idx, ok := byKey[cur]; ok {
				byKey[old] = idx
			}
		}
		missingParents := map[string][]string{}
		var parentProfiles []string
		for i := range rows {
			pid := rows[i].session.GetParentId()
			if pid == "" {
				continue
			}
			if _, ok := byKey[pid]; ok {
				continue
			}
			prof := cmp.Or(rows[i].session.GetProfile(), listed)
			if _, known := missingParents[prof]; !known {
				parentProfiles = append(parentProfiles, prof)
			}
			if !slices.Contains(missingParents[prof], pid) {
				missingParents[prof] = append(missingParents[prof], pid)
			}
		}
		parentTitles := map[string]string{}
		for _, prof := range parentProfiles {
			got, failed := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: missingParents[prof], Profile: prof,
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true}})
			if failed != nil {
				continue
			}
			for _, p := range got.GetSessions() {
				parentTitles[p.GetId()] = b.desk.nameFor(p.GetId(), p.GetTitle(), p.GetPreview())
			}
		}

		// Populate folder, parentName, and search words.
		for i := range rows {
			s := rows[i].session
			if pid := s.GetParentId(); pid != "" {
				if pIdx, ok := byKey[pid]; ok {
					rows[i].parentName = b.name(rows[pIdx])
				} else if title := parentTitles[pid]; title != "" {
					rows[i].parentName = title
				}
			}
			live := b.live(rows[i])
			proj := projectCell(s, live)
			rows[i].words = strings.Join([]string{s.GetId(), s.GetDirectory(), proj, s.GetGitBranch(), s.GetModel(),
				s.GetOwner().GetHost(), rows[i].parentName, s.GetRelation()}, " ")
			if s.GetDirectory() != "" {
				rows[i].folder = fsx.Tilde(s.GetDirectory())
			}
		}

		rows = orderSessionTree(rows, byKey)
		return func() tea.Cmd {
			if ctx.Err() != nil {
				b.reading, b.again = false, false
				return nil
			}
			cmd := b.take(rows, scope, err)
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

func orderSessionTree(rows []listing, byKey map[string]int) []listing {
	children := make([][]int, len(rows))
	var roots []int
	for i, r := range rows {
		pid := r.session.GetParentId()
		if pid != "" {
			if pIdx, ok := byKey[pid]; ok && pIdx != i {
				children[pIdx] = append(children[pIdx], i)
				continue
			}
		}
		roots = append(roots, i)
	}
	sortIndices := func(indices []int, childOrder bool) {
		slices.SortStableFunc(indices, func(a, b int) int {
			x, y := rows[a], rows[b]
			if childOrder {
				return cmp.Or(-compareTime(activity(x.session), activity(y.session)), cmp.Compare(a, b))
			}
			return cmp.Or(
				compareTrue(!x.session.GetArchived(), !y.session.GetArchived()),
				compareTrue(x.session.GetPinned(), y.session.GetPinned()),
				compareTrue(x.session.GetOwner().GetSince() != nil || x.draft != nil, y.session.GetOwner().GetSince() != nil || y.draft != nil),
				-compareTime(activity(x.session), activity(y.session)),
			)
		})
	}
	sortIndices(roots, false)
	for i := range children {
		if len(children[i]) > 1 {
			sortIndices(children[i], true)
		}
	}
	ordered := make([]listing, 0, len(rows))
	visited := make([]bool, len(rows))
	var walk func(idx, depth int)
	walk = func(idx, depth int) {
		if visited[idx] {
			return
		}
		visited[idx] = true
		row := rows[idx]
		row.depth = depth
		ordered = append(ordered, row)
		for _, childIdx := range children[idx] {
			walk(childIdx, depth+1)
		}
	}
	for _, rIdx := range roots {
		walk(rIdx, 0)
	}
	for i := range rows {
		if !visited[i] {
			walk(i, 0)
		}
	}
	return ordered
}

// take takes in the sessions read, with the cursor kept on its session. It does nothing when the scope changed since the read started.
func (b *browser) take(rows []listing, scope sessionScope, err error) tea.Cmd {
	asked := b.noted
	if b.noted && !b.again {
		b.noted = false
		if b.hub.Waiting() {
			b.hub.Quiet()
		}
	}
	if scope != b.scope {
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
	told := err != nil && (!b.failing || asked)
	b.failing = err != nil
	switch {
	case told && len(rows) > 0:
		return b.hub.Fail("Your stored sessions could not be read, so only sessions open in windows are listed. " + lang.Reason(err))
	case told:
		return b.hub.Fail(lang.Reason(err))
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

func (b *browser) openRow(row listing) tea.Cmd {
	if row.draft != nil {
		return b.leave(b.desk.kit.WM.Focus(row.draft))
	}
	return b.use(row.session)
}

func (b *browser) besideRow(row listing) tea.Cmd {
	if row.draft != nil {
		return b.leave(b.desk.kit.WM.Focus(row.draft))
	}
	return b.beside(row.session)
}

func (b *browser) spaceRow(row listing) tea.Cmd {
	if row.draft != nil {
		return b.leave(b.desk.kit.WM.Focus(row.draft))
	}
	return b.space(row.session)
}

// Focuses an already-open window for the session, opens subagents beside their parent, reuses an empty draft window, or opens beside
// existing windows.
func (b *browser) use(session *sessionsv1.Session) tea.Cmd {
	kit := b.desk.kit
	if c := b.desk.showing(session.GetId()); c != nil {
		return b.leave(kit.WM.Focus(c))
	}
	if c := b.desk.showing(session.GetConversationId()); c != nil {
		return b.leave(kit.WM.Focus(c))
	}
	if session.GetRelation() == relationSubagent {
		return b.leave(b.desk.openBeside(session))
	}
	if b.from != nil && kit.WM.Has(b.from.Key()) && b.from.id == "" && strings.TrimSpace(b.from.composer.Value()) == "" {
		return b.leave(b.desk.swap(b.from, session, ""))
	}
	return b.leave(b.desk.openBeside(session))
}

// Opens the session in a new window beside the other windows in the space, or goes to the window that shows it
func (b *browser) beside(session *sessionsv1.Session) tea.Cmd {
	return b.leave(b.desk.openBeside(session))
}

// Opens the session in a window in a new space, or goes to the window that shows it
func (b *browser) space(session *sessionsv1.Session) tea.Cmd {
	if session != nil {
		delete(b.desk.ending, session.GetId())
		delete(b.desk.ending, session.GetConversationId())
		if b.desk.unhide(session.GetId(), session.GetConversationId()) {
			b.desk.restatus()
		}
	}
	kit := b.desk.kit
	c := b.desk.start(session, "")
	if have, _ := kit.WM.Find(c.Key()); have != nil {
		return b.leave(kit.WM.Focus(have))
	}
	space, cmd := kit.WM.AddWorkspace(c.Key(), c)
	return b.leave(tea.Batch(cmd, kit.WM.Switch(kit.WM.IndexOf(space)), kit.WM.Focus(c)))
}

// windowClearing is what a window adds to the server's sentence when work in a session holds up its delete: the command that drops the
// messages waiting in the session and the one that marks its lost turn as handled
var windowClearing = &sessions.Clearing{
	Busy: "Run /queue clear in the session to drop the messages waiting in it, then delete it again.",
	Lost: "Run /discard in the session to mark its lost turn as handled, then delete it again.",
}

// resent sends a change of the session off the UI loop the way every sender of one does (sessions.Resend), reading the session again
// through the session service when it moved on since it was read, then hands the answer to then. A failure raises the hub's toast in the
// words sessions.Told gives it, with clearing for a delete
func resent[R any](d *desk, hub *cards.Hub, session *sessionsv1.Session, clearing *sessions.Clearing,
	send func(ctx context.Context, session *sessionsv1.Session) (R, error), then func(response R) tea.Cmd) tea.Cmd {
	ctx, read := d.kit.Env.Ctx, sessions.Reread(d.sessions, session.GetId(), session.GetProfile())
	return tui.Async(func() func() tea.Cmd {
		response, err := sessions.Resend(ctx, session, read, send)
		return func() tea.Cmd {
			if err != nil {
				return hub.Fail(sessions.Told(lang.Window(), err, clearing))
			}
			return then(response)
		}
	})
}

// Clones the session into a new session in this terminal, then opens the clone just as picking a row opens its session. A clone is a
// plain branch, which reads the session as it is when it copies it, so it carries no counts
func (b *browser) clone(row listing) tea.Cmd {
	name, session := b.name(row), row.session
	b.hub.Busy("Cloning " + name + "...")
	return resent(b.desk, b.hub, session, nil, func(ctx context.Context, _ *sessionsv1.Session) (*sessionsv1.BranchResponse, error) {
		return b.desk.sessions.Branch(ctx, &sessionsv1.BranchRequest{Id: session.GetId(), Profile: session.GetProfile(), Source: "tui"})
	}, func(response *sessionsv1.BranchResponse) tea.Cmd {
		b.hub.Quiet()
		if cloned := response.GetSession(); cloned != nil && cloned.GetId() != "" {
			b.desk.owned[cloned.GetId()] = true
		}
		return b.use(response.GetSession())
	})
}

// Refuses a change to a session this terminal may not write, saying who runs it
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
	// The field starts with the stored title as it is drawn, and a title left as it was renames nothing
	shown := safeLine(session.GetTitle())
	field := cards.Field{Label: "Title", Value: shown}
	return kit.Ask(b.hub, "Rename "+name, field, "Rename", func(title string) tea.Cmd {
		if title == "" || title == shown {
			return nil
		}
		b.hub.Busy("Renaming " + name + "...")
		// A title is no turn's work, so the rename carries the revision it read and no generation
		return resent(b.desk, b.hub, session, nil, func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.RenameResponse, error) {
			revision, _ := sessions.Fences(read)
			return b.desk.sessions.Rename(ctx, &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile(),
				ExpectedRevision: revision})
		}, func(response *sessionsv1.RenameResponse) tea.Cmd {
			return tea.Batch(b.hub.Done(name+" is now called "+safeLine(cmp.Or(response.GetTitle(), title))+"."), b.load())
		})
	})
}

func (b *browser) pin(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	pinned := !row.session.GetPinned()
	if pinned {
		b.hub.Busy("Pinning " + b.name(row) + "...")
	} else {
		b.hub.Busy("Unpinning " + b.name(row) + "...")
	}
	return resent(b.desk, b.hub, row.session, nil, func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.MarkResponse, error) {
		revision, generation := sessions.Fences(read)
		return b.desk.sessions.Mark(ctx, &sessionsv1.MarkRequest{Id: row.session.GetId(), Pinned: &pinned, Profile: row.session.GetProfile(),
			ExpectedRevision: revision, ExpectedGeneration: generation})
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
	archived := !row.session.GetArchived()
	if archived && b.desk.showing(row.session.GetId()) != nil {
		return b.hub.Fail(b.name(row) + " is open in a window. Close the window first, then archive the session.")
	}
	if archived {
		b.hub.Busy("Archiving " + b.name(row) + "...")
	} else {
		b.hub.Busy("Restoring " + b.name(row) + "...")
	}
	return resent(b.desk, b.hub, row.session, nil, func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.MarkResponse, error) {
		revision, generation := sessions.Fences(read)
		return b.desk.sessions.Mark(ctx, &sessionsv1.MarkRequest{Id: row.session.GetId(), Archived: &archived, Profile: row.session.GetProfile(),
			ExpectedRevision: revision, ExpectedGeneration: generation})
	}, func(*sessionsv1.MarkResponse) tea.Cmd {
		done := "Archived " + b.name(row) + "."
		if !archived {
			done = "Restored " + b.name(row) + "."
		} else {
			delete(b.desk.kept, row.session.GetId())
			delete(b.desk.owned, row.session.GetId())
			b.desk.restatus()
		}
		return tea.Batch(b.hub.Done(done), b.load())
	})
}

// Closes a session this terminal runs, which stays stored, or deletes a stored one no process runs, after a yes. Never one a window here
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
			}, func(*agentv1.ShutResponse) tea.Cmd {
				delete(b.desk.kept, id)
				delete(b.desk.owned, id)
				b.desk.restatus()
				return tea.Batch(b.hub.Done(name+" is now closed."), b.load())
			})
		})
		return nil
	}
	b.list.Confirm(cards.Question{Text: "Delete " + name + "? Its messages are gone for good.", Verb: "Delete", Deletes: true}, func() tea.Cmd {
		b.hub.Busy("Deleting " + name + "...")
		return resent(b.desk, b.hub, row.session, windowClearing, func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.DeleteResponse,
			error) {
			revision, generation := sessions.Fences(read)
			return b.desk.sessions.Delete(ctx, &sessionsv1.DeleteRequest{Id: id, Profile: on, ExpectedRevision: revision,
				ExpectedGeneration: generation})
		}, func(*sessionsv1.DeleteResponse) tea.Cmd {
			delete(b.desk.kept, id)
			delete(b.desk.owned, id)
			b.desk.restatus()
			return tea.Batch(b.hub.Done("Deleted "+name+"."), b.load())
		})
	})
	return nil
}

// Saves the session to a file through the shared save flow (save.go)
func (b *browser) export(row listing) tea.Cmd {
	return b.desk.saveFlow(b.desk.kit.Flow(b.hub, "Export"), row.session.GetProfile(), row.session.GetId(), b.name(row))
}

// Opens the delete job on the Session storage page, the one place where old sessions are deleted
func (b *browser) prune() tea.Cmd {
	return b.leave(b.desk.kit.Open(sessionsapp.Storage, profile.Join(b.profile, sessionsapp.StorageDelete)))
}

// One thing a screen does, as a row in the view listing all it does: its words, the heading above it, the keymap action with the key that
// does it straight from the screen, the word on its button, and what it does
type deed struct {
	title, group, action, verb string
	run                        func() tea.Cmd
}

// View over the hub of everything a screen does, under headings, each row with the key that does it straight from the screen when its
// action has a key. Enter closes the view first, then does the highlighted action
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
		Columns: []render.Column{{}, {Right: true}},
		Rows: func() [][]string {
			rows := make([][]string, len(deeds))
			for i, d := range deeds {
				rows[i] = []string{d.title, render.Dim(kit.Env.Keys.Reach(d.action), t)}
			}
			return rows
		},
		Group: func(i int) string { return deeds[i].group },
		Empty: func() string { return "No actions yet." },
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
