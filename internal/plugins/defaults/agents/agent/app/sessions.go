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

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsapp "github.com/nickheyer/icebath/v2/internal/sessions/app"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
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

// sessionLimit is the maximum number of sessions requested per list load.
const sessionLimit = 200

// sessionsSpacing sets the minimum interval between session list refreshes.
const sessionsSpacing = 500 * time.Millisecond

var sessionsKeys = []keys.Action{
	// Most actions omit default keys so numbered hub hints work; leave ctrl+d/delete, ctrl+t, and ctrl+o direct for pick-list use.
	{ID: "agent.sessions.beside", Context: sessionsContext, Label: "open beside", Doc: "Open the session in a new window beside this one"},
	{ID: "agent.sessions.space", Context: sessionsContext, Label: "new space", Doc: "Open the session in a new space"},
	{ID: "agent.sessions.clone", Context: sessionsContext, Label: "clone", Doc: "Clone the session into a new session in this terminal", Default: []string{"ctrl+t"}},
	{ID: "agent.sessions.pin", Context: sessionsContext, Label: "pin", Doc: "Pin the session, or unpin it"},
	{ID: "agent.sessions.archive", Context: sessionsContext, Label: "archive", Doc: "Archive the session, or restore it"},
	{ID: "agent.sessions.archived", Context: sessionsContext, Label: "filter", Doc: "Cycle session filter: All, Active, Archived"},
	{ID: "agent.sessions.export", Context: sessionsContext, Label: "export", Doc: "Save the session to a file"},
	{ID: "agent.sessions.close", Context: sessionsContext, Label: "close", Doc: "Close the running session while keeping it in your sessions"},
	{ID: "agent.sessions.delete", Context: sessionsContext, Label: "delete", Doc: "Delete the session permanently", Default: []string{"ctrl+d", "delete"}},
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

// listing represents one row in the sessions browser, including search text, hierarchy metadata, and any unsaved draft.
type listing struct {
	session    *sessionsv1.Session
	words      string
	folder     string
	depth      int
	parentName string
	draft      *chat
}

// browser manages the overlay listing all live and stored sessions for a profile.
type browser struct {
	desk *desk
	// Active chat window when the browser opened. A picked session replaces it only if empty.
	from *chat
	hub  *cards.Hub
	list *cards.List
	rows []listing
	// Profile filter. Empty selects the terminal's current profile.
	profile     string
	scope       sessionScope
	hasArchived bool
	loaded      bool
	err         error
	// failing records whether the previous load failed so error toasts are shown only on transitions or explicit refreshes.
	failing bool
	// version increments on every reload to invalidate memoized row and detail state.
	version int
	memo    rowsMemo
	// Cached state labels and detail blocks indexed by row.
	states  []string
	details []sessionDetail
	// Canceled when the browser closes, stopping watches and pending reads.
	ctx context.Context
	// reading/again serialize reloads while coalescing concurrent refresh requests.
	reading, again bool
	// noted tracks whether a user-requested refresh is showing a loading indicator.
	noted bool
}

// sessionDetail caches rendered detail lines and column visibility flags for a row.
type sessionDetail struct {
	ok, preview, count bool
	lines              []string
}

// name returns the display name for a session row (matching desk.nameFor).
func (b *browser) name(row listing) string {
	if row.draft != nil {
		return row.draft.Title()
	}
	return b.desk.nameFor(row.session.GetId(), row.session.GetTitle(), row.session.GetPreview())
}

// titled returns the styled display title for a row, dimmed when untitled and indented when nested under a parent.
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

// live returns the server's live state for the session, or nil if inactive or being released.
func (b *browser) live(row listing) *agentv1.LiveSession {
	live := b.desk.registry.of(row.session.GetId())
	if live != nil && b.desk.isEnding(live) {
		return nil
	}
	return live
}

// writable reports whether this terminal owns or may modify the session.
func (b *browser) writable(row listing) bool {
	if row.draft != nil {
		return true
	}
	said, _ := b.runBy(row)
	return said == ""
}

// runBy returns the owner label if the session is read-only to this terminal, and reports whether it already advises cloning.
func (b *browser) runBy(row listing) (string, bool) {
	if row.draft != nil {
		return "", false
	}
	return b.desk.sessionRunBy(row.session.GetId(), row.session.GetSource(), row.session.GetOwner())
}

// running reports whether the server is actively running the session for this terminal.
func (b *browser) running(row listing) bool {
	live := b.live(row)
	return live != nil && live.GetMine()
}

// canEnd reports whether this tab may close or delete the session (not held open by a peer tab).
func (b *browser) canEnd(row listing) bool {
	if !b.writable(row) {
		return false
	}
	live := b.live(row)
	return live == nil || live.GetMine()
}

// projectCell returns the sanitized project name or directory basename for a session row.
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

// sessionColumns defines the table columns for the sessions browser.
var sessionColumns = []render.Column{{Title: "Session"}, {Title: "Project", Rank: -4}, {}, {Title: "First message", Flex: 1, Rank: -3},
	{Title: "Messages", Right: true, Rank: -2}, {Title: "Last used", Right: true, Rank: -1}}

func (b *browser) open(filter string) tea.Cmd {
	kit := b.desk.kit
	t := kit.Env.Theme
	if strings.EqualFold(strings.TrimSpace(filter), "active") {
		b.scope = scopeActive
		filter = ""
	}
	// Cancel watchers and pending reads when the browser closes.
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
		// Rebuild rows only when reload version, live registry, window count, theme, or date changes.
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
		// Cache each row's detail lines until rows or visible columns change.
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
		Empty: func() string {
			switch b.scope {
			case scopeActive:
				return tui.Waiting(b.loaded, b.err, "No active sessions in this terminal.")
			case scopeArchived:
				return tui.Waiting(b.loaded, b.err, "No archived sessions.")
			}
			if b.hasArchived {
				return tui.Waiting(b.loaded, b.err, "No active sessions. Choose Archived to view archived sessions.")
			}
			return tui.Waiting(b.loaded, b.err, "No sessions yet.")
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
			"hub.use":                 func(_ *cards.List, i int) tea.Cmd { return b.openRow(b.rows[i]) },
			"agent.sessions.new":      func(*cards.List, int) tea.Cmd { return b.fresh() },
			"hub.rename":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.edit":                func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.rename) },
			"hub.remove":              func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.delete) },
			"hub.refresh":             func(*cards.List, int) tea.Cmd { return b.reread() },
			"agent.sessions.beside":   func(_ *cards.List, i int) tea.Cmd { return b.besideRow(b.rows[i]) },
			"agent.sessions.space":    func(_ *cards.List, i int) tea.Cmd { return b.spaceRow(b.rows[i]) },
			"agent.sessions.clone":    func(_ *cards.List, i int) tea.Cmd { return b.clone(b.rows[i]) },
			"agent.sessions.pin":      func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.pin) },
			"agent.sessions.archive":  func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.archive) },
			"agent.sessions.archived": func(*cards.List, int) tea.Cmd { return b.showArchived() },
			"agent.sessions.export":   func(_ *cards.List, i int) tea.Cmd { return b.export(b.rows[i]) },
			"agent.sessions.close":    func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.close) },
			"agent.sessions.delete":   func(_ *cards.List, i int) tea.Cmd { return b.writes(b.rows[i], b.delete) },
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
	// Refresh the browser whenever live session state changes.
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

// archivedHint returns the hint for switching between All, Active, and Archived views.
func (b *browser) archivedHint() wm.Hint {
	switch b.scope {
	case scopeAll:
		if len(b.rows) == 0 && b.hasArchived {
			return wm.Hint{Action: "agent.sessions.archived", Label: "archived"}
		}
		return wm.Hint{Action: "agent.sessions.archived", Label: "active"}
	case scopeActive:
		return wm.Hint{Action: "agent.sessions.archived", Label: "archived"}
	}
	return wm.Hint{Action: "agent.sessions.archived", Label: "all"}
}

// hints returns primary actions for a session row, keeping delete near the front so narrow terminals keep it visible.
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
	}
	if b.canEnd(row) {
		hints = append(hints, wm.Hint{Action: "agent.sessions.delete"})
	}
	hints = append(hints, wm.Hint{Action: "hub.rename"})
	if shown || !b.canEnd(row) {
		hints = append(hints, b.pinHint(row))
	} else {
		hints = append(hints, wm.Hint{Action: "agent.sessions.beside"})
	}
	return append(hints, wm.Hint{Action: "agent.sessions.more"})
}

// pinHint returns the pin or unpin action hint for the row.
func (b *browser) pinHint(row listing) wm.Hint {
	if row.session.GetPinned() {
		return wm.Hint{Action: "agent.sessions.pin", Label: "unpin"}
	}
	return wm.Hint{Action: "agent.sessions.pin"}
}

// more opens a secondary overlay listing all session and browser actions with their keybindings.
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
				if b.canEnd(r) {
					if b.running(r) && !shown {
						deeds = append(deeds, deed{"Close, keeping it in your sessions", own, "agent.sessions.close", "close", func() tea.Cmd { return b.close(r) }})
					}
					deeds = append(deeds, deed{"Delete", own, "agent.sessions.delete", "delete", func() tea.Cmd { return b.delete(r) }})
				}
			}
		}
	}
	const all = "All sessions"
	shows := deed{"Show active sessions in this terminal", all, "agent.sessions.archived", "active", b.showArchived}
	switch {
	case b.scope == scopeAll && len(b.rows) == 0 && b.hasArchived:
		shows = deed{"Show archived sessions", all, "agent.sessions.archived", "archived", b.showArchived}
	case b.scope == scopeActive:
		shows = deed{"Show archived sessions", all, "agent.sessions.archived", "archived", b.showArchived}
	case b.scope == scopeArchived:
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

// fresh opens a new blank session in place of the browser.
func (b *browser) fresh() tea.Cmd {
	return b.leave(b.desk.kit.WM.OpenHere(b.desk.start(nil, b.profile)))
}

// showArchived cycles the scope filter, jumping straight to Archived when All is empty and archived sessions exist.
func (b *browser) showArchived() tea.Cmd {
	if b.scope == scopeAll && len(b.rows) == 0 && b.hasArchived {
		b.scope = scopeArchived
		return b.reread()
	}
	b.scope = (b.scope + 1) % 3
	return b.reread()
}

// writes executes change if the session is writable by this terminal, or displays the owning process error.
func (b *browser) writes(row listing, change func(row listing) tea.Cmd) tea.Cmd {
	if row.draft != nil {
		return nil
	}
	if said, advised := b.runBy(row); said != "" {
		if !advised {
			said += " Clone it to change it here."
		}
		return b.hub.Fail(said)
	}
	return change(row)
}

// state summarizes a session's current status flags (window placement, owner/activity, pinned, archived).
func (b *browser) state(row listing) string {
	var words []string
	id, live := row.session.GetId(), b.live(row)
	shown, other := b.desk.showing(id), b.desk.sessionRunner(id, row.session.GetSource(), row.session.GetOwner())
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

// when formats the session's last activity timestamp concisely.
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

// origin returns a readable label for where a session was created.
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
	case sessions.SourceKanban:
		return "a Kanban task"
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
	switch said, advised := b.runBy(row); {
	case said != "":
		if !advised {
			said += " Clone it to edit."
		}
		stateBlock = []string{render.Warm(said, t)}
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
	// Session metadata stored alongside the session record.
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
	if badge := approvalsconfig.ModeBadge(s.GetApprovalMode()); badge != "" {
		size = append(size, badge)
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

// load triggers a reload or queues one follow-up reload if a read is already in progress.
func (b *browser) load() tea.Cmd {
	if b.reading {
		b.again = true
		return nil
	}
	b.reading = true
	return b.read()
}

// reread triggers a user-initiated reload and shows a loading indicator until it completes.
func (b *browser) reread() tea.Cmd {
	b.hub.Busy("Loading sessions...")
	b.noted = true
	return b.load()
}

// read loads stored sessions, active sessions, child subagents, and parent titles, then orders them as a tree.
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

		hasArchived := false
		if scope == scopeAll && len(rows) == 0 && err == nil {
			if archived, checkErr := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{
				Limit:           1,
				IncludeArchived: true,
				IncludeChildren: true,
				Profile:         listed,
			}}); checkErr == nil {
				for _, s := range archived.GetSessions() {
					if s.GetArchived() {
						hasArchived = true
						break
					}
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
		parentSessions := map[string]*sessionsv1.Session{}
		for _, prof := range parentProfiles {
			got, failed := b.desk.sessions.List(ctx, &sessionsv1.ListRequest{Filter: &sessionsv1.Filter{Ids: missingParents[prof], Profile: prof,
				IncludeArchived: true, IncludeHidden: true, IncludeChildren: true, IncludeEmpty: true}})
			if failed != nil {
				continue
			}
			for _, p := range got.GetSessions() {
				parentSessions[p.GetId()] = p
			}
		}

		for i := range rows {
			if dir := rows[i].session.GetDirectory(); dir != "" {
				rows[i].folder = fsx.Tilde(dir)
			}
		}

		rows = orderSessionTree(rows, byKey)
		return func() tea.Cmd {
			if ctx.Err() != nil {
				b.reading, b.again = false, false
				return nil
			}
			// Populate parent titles, live project names, and search words on the UI thread so desk and registry maps are never read
			// or mutated concurrently.
			parentTitles := make(map[string]string, len(parentSessions))
			for id, p := range parentSessions {
				parentTitles[id] = b.desk.nameFor(id, p.GetTitle(), p.GetPreview())
			}
			orderedKey := make(map[string]int, len(rows)*2)
			for i := range rows {
				s := rows[i].session
				orderedKey[s.GetId()] = i
				if conv := s.GetConversationId(); conv != "" {
					orderedKey[conv] = i
				}
			}
			for old, cur := range lineages {
				if idx, ok := orderedKey[cur]; ok {
					orderedKey[old] = idx
				}
			}
			for i := range rows {
				s := rows[i].session
				if pid := s.GetParentId(); pid != "" {
					if pIdx, ok := orderedKey[pid]; ok {
						rows[i].parentName = b.name(rows[pIdx])
					} else if title := parentTitles[pid]; title != "" {
						rows[i].parentName = title
					}
				}
				live := b.live(rows[i])
				proj := projectCell(s, live)
				rows[i].words = strings.Join([]string{s.GetId(), s.GetDirectory(), proj, s.GetGitBranch(), s.GetModel(),
					s.GetOwner().GetHost(), rows[i].parentName, s.GetRelation()}, " ")
			}
			cmd := b.take(rows, scope, hasArchived, err)
			if !b.again {
				b.reading = false
				return cmd
			}
			b.again = false
			// Enforce minimum spacing before starting the coalesced follow-up read.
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

// take applies newly loaded session rows while preserving the current cursor selection when the scope matches.
func (b *browser) take(rows []listing, scope sessionScope, hasArchived bool, err error) tea.Cmd {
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
	b.rows, b.hasArchived, b.loaded, b.version = rows, hasArchived, true, b.version+1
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
		return b.hub.Fail("Could not load stored sessions, showing only open windows. " + lang.Reason(err))
	case told:
		return b.hub.Fail(lang.Reason(err))
	}
	return nil
}

// compareTrue sorts true before false.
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

// watch subscribes to session store change events and coalesces burst updates into single reloads.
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

// beside opens the session in a new window beside existing ones, or focuses its open window.
func (b *browser) beside(session *sessionsv1.Session) tea.Cmd {
	return b.leave(b.desk.openBeside(session))
}

// space opens the session in a new workspace, or focuses its open window.
func (b *browser) space(session *sessionsv1.Session) tea.Cmd {
	if session != nil {
		b.desk.cancelRelease(session.GetId(), session.GetConversationId())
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

// windowClearing provides follow-up hints when deletion is blocked by queued messages or a lost turn.
var windowClearing = &sessions.Clearing{
	Busy: "Run /queue clear in the session to clear queued messages, then try deleting again.",
	Lost: "Run /discard in the session to mark its lost reply as handled, then try deleting again.",
}

// resent runs a session mutation off the UI loop via sessions.Resend and displays localized errors on failure.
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

// clone creates a new branched session owned by this terminal and opens it.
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

// notWritable displays an error when trying to modify a session owned by another process.
func (b *browser) notWritable(row listing) tea.Cmd {
	said, advised := b.runBy(row)
	if !advised {
		said += " Clone it to change it here."
	}
	return b.hub.Fail(said)
}

func (b *browser) rename(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	kit := b.desk.kit
	name := b.name(row)
	session := row.session
	// Pre-fill the field with the sanitized title and ignore unchanged or empty values.
	shown := safeLine(session.GetTitle())
	field := cards.Field{Label: "Title", Value: shown}
	return kit.Ask(b.hub, "Rename "+name, field, "Rename", func(title string) tea.Cmd {
		if title == "" || title == shown {
			return nil
		}
		b.hub.Busy("Renaming " + name + "...")
		// Pass the current revision for optimistic concurrency. Generation is not needed for metadata changes.
		return resent(b.desk, b.hub, session, nil, func(ctx context.Context, read *sessionsv1.Session) (*sessionsv1.RenameResponse, error) {
			revision, _ := sessions.Fences(read)
			return b.desk.sessions.Rename(ctx, &sessionsv1.RenameRequest{Id: session.GetId(), Title: title, Profile: session.GetProfile(),
				ExpectedRevision: revision})
		}, func(response *sessionsv1.RenameResponse) tea.Cmd {
			return tea.Batch(b.hub.Done("Renamed "+name+" to "+safeLine(cmp.Or(response.GetTitle(), title))+"."), b.load())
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

// close stops and releases an active session owned by this terminal while keeping its stored history.
func (b *browser) close(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	if !b.canEnd(row) {
		return b.hub.Fail(b.name(row) + " is open in another window. Close that window first.")
	}
	kit := b.desk.kit
	name, id, conv, on := b.name(row), row.session.GetId(), row.session.GetConversationId(), row.session.GetProfile()
	if b.desk.showing(id) != nil {
		return b.hub.Fail(name + " is open in a window. Close the window first.")
	}
	if !b.running(row) {
		return b.hub.Fail(name + " is not currently running.")
	}
	b.list.Confirm(cards.Question{Text: "Close " + name + "? It stops running and stays in your sessions.", Verb: "Close"}, func() tea.Cmd {
		b.hub.Busy("Closing " + name + "...")
		return tui.Call(b.hub, func() (*agentv1.ShutResponse, error) {
			return b.desk.agents.Shut(kit.Env.Ctx, &agentv1.ShutRequest{SessionId: id, Profile: on})
		}, func(*agentv1.ShutResponse) tea.Cmd {
			b.desk.forget(id, conv)
			if b.desk.registry != nil && b.desk.registry.of(id) != nil {
				if b.desk.ending == nil {
					b.desk.ending = map[string]bool{}
				}
				b.desk.ending[id] = true
				if conv != "" {
					b.desk.ending[conv] = true
				}
			}
			b.desk.restatus()
			return tea.Batch(b.hub.Done("Closed "+name+"."), b.load())
		})
	})
	return nil
}

// refusedSessionID extracts the blocking session ID from a state-authority refusal detail, falling back to fallback.
func refusedSessionID(detail, fallback string) string {
	for _, prefix := range []string{"work on session ", "session "} {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(detail), prefix); ok {
			if fields := strings.Fields(rest); len(fields) > 0 && fields[0] != "" {
				return fields[0]
			}
		}
	}
	return fallback
}

// deleteSession permanently deletes id after clearing any interrupted turns or idle queued prompts blocking confirmed deletion.
func (d *desk) deleteSession(ctx context.Context, current *sessionsv1.Session, id, profile string) (*sessionsv1.DeleteResponse, error) {
	read := sessions.Reread(d.sessions, id, profile)
	discarded := map[string]bool{}
	cleared := map[string]bool{}
	var queued []string
	defer func() {
		// Release any idle runs loaded solely to clear stale queued prompts if deletion did not complete.
		if d.agents == nil {
			return
		}
		for _, target := range queued {
			_, _ = d.agents.Shut(ctx, &agentv1.ShutRequest{SessionId: target, Profile: profile, Idle: true})
		}
	}()
	for range 8 {
		response, err := sessions.Resend(ctx, current, read, func(ctx context.Context, latest *sessionsv1.Session) (*sessionsv1.DeleteResponse, error) {
			revision, generation := sessions.Fences(latest)
			return d.sessions.Delete(ctx, &sessionsv1.DeleteRequest{
				Id:                 id,
				Profile:            profile,
				ExpectedRevision:   revision,
				ExpectedGeneration: generation,
			})
		})
		if err == nil {
			queued = nil
			return response, nil
		}
		refusal, ok := fault.Refused(err)
		if !ok {
			return nil, err
		}
		target := refusedSessionID(refusal.Detail, id)
		switch refusal.Reason {
		case fault.ReasonUnknownExecution:
			if discarded[target] {
				return nil, err
			}
			discarded[target] = true
			if _, dropErr := d.sessions.Discard(ctx, &sessionsv1.DiscardRequest{Session: target, Profile: profile}); dropErr != nil {
				if target == id || discarded[id] {
					return nil, err
				}
				discarded[id] = true
				if _, fallbackErr := d.sessions.Discard(ctx, &sessionsv1.DiscardRequest{Session: id, Profile: profile}); fallbackErr != nil {
					return nil, err
				}
			}
			// Re-read after resolving unknown turns so Delete sends the bumped revision and generation.
			current, _ = read(ctx)
		case fault.ReasonSessionBusy:
			if d.agents == nil || cleared[target] {
				return nil, err
			}
			cleared[target] = true
			if _, clearErr := d.agents.ClearQueue(ctx, &agentv1.ClearQueueRequest{SessionId: target, Profile: profile}); clearErr != nil {
				return nil, err
			}
			queued = append(queued, target)
			// Re-read after clearing queued prompts so Delete sends the latest revision and generation.
			current, _ = read(ctx)
		default:
			return nil, err
		}
	}
	return nil, fault.Refuse(fault.ReasonSessionBusy, "session_id", "session "+id+" has work running")
}

// delete permanently deletes any session owned by this terminal, closing or replacing open windows showing it.
func (b *browser) delete(row listing) tea.Cmd {
	if !b.writable(row) {
		return b.notWritable(row)
	}
	if !b.canEnd(row) {
		return b.hub.Fail(b.name(row) + " is open in another window. Close that window first.")
	}
	name, id, conv, on := b.name(row), row.session.GetId(), row.session.GetConversationId(), row.session.GetProfile()
	live := b.live(row)
	shown := b.desk.showing(id)
	if shown == nil && conv != "" {
		shown = b.desk.showing(conv)
	}
	if live.GetBusy() || (shown != nil && shown.log.busy) {
		return b.hub.Fail(name + " is still replying. Stop the reply first, then delete the session.")
	}
	b.list.Confirm(cards.Question{Text: "Delete " + name + "? Its messages will be permanently deleted.", Verb: "Delete", Deletes: true}, func() tea.Cmd {
		b.desk.cancelRelease(id, conv)
		if b.desk.ending == nil {
			b.desk.ending = map[string]bool{}
		}
		b.desk.ending[id] = true
		if conv != "" {
			b.desk.ending[conv] = true
		}
		b.hub.Busy("Deleting " + name + "...")
		ctx := b.desk.kit.Env.Ctx
		return tui.Async(func() func() tea.Cmd {
			response, err := b.desk.deleteSession(ctx, row.session, id, on)
			return func() tea.Cmd {
				if err != nil {
					delete(b.desk.ending, id)
					if conv != "" {
						delete(b.desk.ending, conv)
					}
					b.desk.restatus()
					return b.hub.Fail(sessions.Told(lang.Window(), err, windowClearing))
				}
				gone := map[string]bool{id: true}
				ids := []string{id}
				if conv != "" {
					gone[conv] = true
					ids = append(ids, conv)
				}
				for _, removed := range response.GetIds() {
					if removed != "" && !gone[removed] {
						gone[removed] = true
						ids = append(ids, removed)
					}
				}
				b.desk.forget(ids...)
				var closed tea.Cmd
				closed, b.from = b.desk.closeDeleted(gone, b.from)
				if b.desk.registry == nil || b.desk.registry.of(id) == nil {
					for removed := range gone {
						delete(b.desk.ending, removed)
					}
				}
				b.desk.restatus()
				return tea.Batch(closed, b.hub.Done("Deleted "+name+"."), b.load())
			}
		})
	})
	return nil
}

// export launches the shared export flow (save.go) for the selected session.
func (b *browser) export(row listing) tea.Cmd {
	return b.desk.saveFlow(b.desk.kit.Flow(b.hub, "Export"), row.session.GetProfile(), row.session.GetId(), b.name(row))
}

// prune opens the Session storage page to delete old stored sessions.
func (b *browser) prune() tea.Cmd {
	return b.leave(b.desk.kit.Open(sessionsapp.Storage, profile.Join(b.profile, sessionsapp.StorageDelete)))
}

// deed describes one action entry in the More actions overlay.
type deed struct {
	title, group, action, verb string
	run                        func() tea.Cmd
}

// showDeeds opens the overlay listing all actions grouped by section, closing before running the selected action.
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
			t := kit.Env.Theme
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
