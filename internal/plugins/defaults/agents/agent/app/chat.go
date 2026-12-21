package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	extensionsapp "github.com/nickheyer/icebath/v2/internal/extensions/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// reconnect is the initial backoff delay before retrying a dropped stream, doubling up to reconnectMost.
	reconnect     = 3 * time.Second
	reconnectMost = time.Minute
	completions   = 50
)

// noProvider is shown in an empty window when no provider in the profile is ready.
const noProvider = "No provider is ready. Connect a provider in /providers."

// chat represents a session window containing a transcript, docks, and composer.
type chat struct {
	desk     *desk
	kit      *tui.Kit
	composer *cards.Composer
	// Tracks approval and question set IDs already surfaced so stream replays do not re-trigger them.
	callers map[string]bool
	// Cached goal row rendered above the prompt, or nil when no goal is set.
	goalRows *goalLine
	// Per-window detail level set by /detail --session. Empty inherits the terminal detail level.
	ownDetail string
	// Last rendered session duration string in the status line.
	timedText string
	// Focus counter snapshot from when this window was last focused.
	frontSeen int
	// Session IDs in this conversation's continuation chain (oldest first). docksOf mirrors it for off-UI dock loads.
	lineage []string
	docksOf atomic.Value
	// Cached directory listings for prompt path completion. pathsFrom tracks the pending prompt text.
	folders   cards.Folders
	pathsFrom string
	// Monotonic counters for slash completion and suggestion requests used to discard stale async responses.
	slashed   atomic.Int64
	suggested atomic.Int64
	markdown  *render.Markdown
	// Wheel accumulators for transcript, completion popup, and prompt scrolling.
	wheel       *wheel.Wheel
	popupWheel  *wheel.Wheel
	promptWheel *wheel.Wheel
	// Executed liner commands (such as ! shell lines), ordered chronologically with any active run last.
	runs    []*lineRun
	sheet   *approval
	inquiry *inquiry
	// Active custom-answer state for a pending agent question.
	typing   *answering
	commands []*slashv1.Command
	// Server tool metadata keyed by tool name.
	tools map[string]*toolsv1.Tool
	// Profile active when commands, tools, and splash settings were last loaded.
	read string
	// Unique window key used before a session ID is assigned.
	key string
	// Active session ID and root conversation ID across context compressions.
	id, conversation string
	// Session profile name. Empty uses the active terminal profile until the session is created.
	profile string
	title   string
	// Title requested via /new or /clear before session creation.
	named string
	// Sequential window number ("Session N" fallback), cached first user message, and scanned transcript entry count.
	number  int
	first   string
	scanned int
	// Session working directory from the latest state, or empty before the first state arrives.
	folder  string
	located bool
	keptCwd bool
	// Previous session ID replaced by /clear, sent with the first message for reset hooks.
	left string
	// Window open timestamp used for quit summary duration.
	tookUp time.Time
	// Timestamp of the last completed reply, used to prioritize reply copying over older text selections.
	answered time.Time
	// Pending image attachments and display text with folded paste chips for the outgoing message.
	images   []*sessionsv1.Media
	typedAs  string
	starting bool
	swapping bool
	entering bool
	replying bool
	// True when opened on a session owned by another process, terminal, or Kanban worker so readOnly() holds before state arrives.
	kanban        bool
	foreign       bool
	foreignOwner  *sessionsv1.Owner
	foreignHolder string
	foreignBy     string
	// Last Watch stream cursor epoch and sequence number for incremental resume across reconnects.
	streamEpoch string
	lastSeq     uint64
	hasSeq      bool
	// Approval request ID being denied via composer reply, and the last approval outcome.
	replyTo string
	outcome string
	unseen  bool
	// Whether the subagent view hint was already shown for the current reply.
	agentsTold bool
	// Provider readiness error message for empty windows, or "" when ready.
	stranded string
	// Consecutive reconnect attempts and stream generation counter.
	redials, dialing int
	// Request counters for async UI reads to discard stale responses.
	asked struct{ hint, profile, ready, splash int }
	// Queued SendRequests buffered while the initial session is being created.
	waiting   []*agentv1.SendRequest
	epoch     int
	stop      context.CancelFunc
	watchDone chan struct{}
	// Transcript size reported to the server (size.go).
	size sizing
	// Selected rewind target for editing an earlier message, and timestamp of the last Esc press.
	editing *rewinding
	// Queued message ID currently being edited in the composer.
	requeue string
	primed  time.Time
	// Suppresses restoring rewound text into the composer during an edit.
	quiet bool

	log   transcript
	folds map[string]bool
	// extMsgs maps "<extension>\x00<id>" to aside indices in log.asides for in-place extension message edits.
	extMsgs map[string]int
	// Cached full tool output files keyed by path.
	keptFiles map[string]*keptFile
	expanded  bool
	// Whether folded pastes in sent user messages are expanded.
	pastesOpen bool
	thinking   string
	// Rendered markdown cache keyed by text and wrap width, with markGen for garbage collection.
	rendered map[markdownOf]*markdownLines
	markGen  int
	// Cached rendered transcript parts and invalidation state.
	painted painting
	// Streaming markdown renderers, adaptive pacing state, and the next scheduled redraw time.
	streaming, thought     render.Stream
	liveReply, liveThought pacing
	dueAt                  time.Time
	// Cached subagent spawn tree layout and status readout for the active reply.
	spawned spawnDrawing
	hud     spawnReadout
	// Monotonic counter incremented when tool metadata changes.
	toolsRead int
	lines     []row
	rows      int
	shown     int
	top       int
	follow    bool
	prompt    int
	// Cached transcript scrollbar geometry and drag/hover state.
	bar      cards.Scrollbar
	barDrawn barDrawing
	barX     int
	grip     render.Grip
	// Window width as last laid out, and the first row below its transcript and docks, where the gap above the prompt begins.
	cols, below int
	// Content width excluding beside-transcript panels, bottom band Y offset, and active mouse-drag region.
	wide       int
	bandAt     int
	aroundHeld string
	// Completion popup screen position, clipped top rows, and visible row count.
	popAt, popCut, popShown int
	// True while dragging a mouse text selection in the composer.
	selecting bool
	// Cached plugin dock contents, fold state, busy flag, and refresh wake channel.
	docked []dockedNow
	// Scroll state per dock key and docks laid out in the current frame.
	panes map[string]*dockPane
	laid  []*dockPane
	// Row count occupied by plugin docks above the transcript.
	above   int
	folded  bool
	working atomic.Bool
	poke    chan struct{}
	// Beside-transcript plugin layout and recent session lifecycle events.
	flanked flanking
	did     doings
	// Tool lines focus view hid during the reply running now and the tool of the last one, told when the reply ends (focus.go).
	hidden   int
	lastTool string
	// Live and archived subagent spawn trees and ticker state.
	spawn    spawnState
	counting bool
	// Open spawn tree modal while visible.
	tree *spawnScreen
	// Delegation limits, async refresh flags, and waiting subagent list snapshot.
	limits   *agentv1.SubagentsResponse
	limiting bool
	relimit  bool
	listed   *agentv1.SubagentsResponse
	waitRows []*agentv1.Subagent
	relisted int
	// True when the current draft originated from voice input.
	voiced bool
	// New-window splash animation and cache state.
	intro splash
	// Active account-limit sheet and the provider it applies to.
	limit    *limitSheet
	limitFor string
	// Active reply-failure sheet with recovery actions.
	failing *failureSheet
	// Active re-authentication sheet and pending conversation ID awaiting provider state.
	signIn    *signInSheet
	signInFor string
	// Open facts sheet, cached facts, and provider account count.
	panel     *factsSheet
	factsSaid saidFacts
	accounts  int32
	counted   string
	// Layout state for session facts placed inside window content.
	inside factsInside
	// Open queue management modal.
	board *queueBoard
	// Active async operations shown with a spinner in the transcript and status line.
	errands []errand
	errandN int
	spun    int
	// Buffered events from the active Watch stream awaiting UI processing.
	box *inbox
	// Target working directory while verifying local existence off the UI thread.
	toward string
	// Liner hints appended to the empty composer placeholder.
	hinted []string
	// Cached markdown from the previous width/theme for fast resize restoration.
	drawnBefore markdownAt
}

// Transcript status texts shown while opening or reconnecting a session stream.
const (
	openingWords   = "Opening the session..."
	reconnectWords = "Connecting again..."
)

// streamFrame is the minimum interval between batching Watch stream events to the UI loop.
const streamFrame = time.Second / 30

// errand tracks an in-flight async operation with its label and start time.
type errand struct {
	id    int
	text  string
	since time.Time
}

// await registers a spinner errand and returns a callback to clear it.
func (c *chat) await(text string) func() {
	c.errandN++
	id := c.errandN
	c.errands = append(c.errands, errand{id: id, text: text, since: time.Now()})
	return func() {
		c.errands = slices.DeleteFunc(c.errands, func(e errand) bool { return e.id == id })
	}
}

// watched pairs a WatchResponse with a flag indicating whether it came from the initial stream replay.
type watched struct {
	response *agentv1.WatchResponse
	replay   bool
}

// openingQuiet and openingMost control how initial stream replay events are batched.
const (
	openingQuiet = 120 * time.Millisecond
	openingMost  = 2 * time.Second
)

// inbox buffers Watch stream events off the UI thread and delivers them at most once per frame.
type inbox struct {
	mu     sync.Mutex
	events []watched
	queued bool
	ended  bool
	err    error
	// Callback to clear the stream opening spinner once the first events arrive.
	reading func()
	// Batches initial back-to-back replay events until quiet or openingMost elapses so partial session state is never rendered.
	opening bool
	settle  *time.Timer
	began   time.Time
	// True if the initial batch flushed at openingMost while replay events were still arriving.
	cut bool
}

// keep buffers a stream event and schedules delivery to the UI loop.
func (b *inbox) keep(event watched, send func()) {
	b.mu.Lock()
	b.events = append(b.events, event)
	if b.opening {
		switch {
		case b.settle == nil:
			b.began = time.Now()
			b.settle = time.AfterFunc(openingQuiet, func() { b.opened(send) })
		case time.Since(b.began) < openingMost:
			b.settle.Reset(openingQuiet)
		}
		b.mu.Unlock()
		return
	}
	queue := !b.queued
	b.queued = true
	b.mu.Unlock()
	if queue {
		time.AfterFunc(streamFrame, send)
	}
}

// opened flushes the initial stream batch once.
func (b *inbox) opened(send func()) {
	b.mu.Lock()
	if !b.opening {
		b.mu.Unlock()
		return
	}
	b.opening = false
	b.cut = time.Since(b.began) >= openingMost
	queue := !b.queued
	b.queued = true
	b.mu.Unlock()
	if queue {
		send()
	}
}

// Reports whether the initial stream batch finished before openingMost elapsed.
func (b *inbox) whole() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.cut
}

// end records stream termination and schedules final UI delivery.
func (b *inbox) end(err error, send func()) {
	b.mu.Lock()
	b.ended, b.err = true, err
	b.opening = false
	if b.settle != nil {
		b.settle.Stop()
	}
	queue := !b.queued
	b.queued = true
	b.mu.Unlock()
	if queue {
		send()
	}
}

// take drains buffered events and termination status in arrival order.
func (b *inbox) take() ([]watched, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	events, ended, err := b.events, b.ended, b.err
	b.events, b.queued, b.ended = nil, false, false
	return events, ended, err
}

// resume exits opening-batch mode immediately when a Watch stream resumes incrementally from a retained sequence cursor.
func (b *inbox) resume(send func()) {
	b.mu.Lock()
	if !b.opening {
		b.mu.Unlock()
		return
	}
	b.opening = false
	if b.settle != nil {
		b.settle.Stop()
	}
	queue := len(b.events) > 0 && !b.queued
	if queue {
		b.queued = true
	}
	b.mu.Unlock()
	if queue {
		send()
	}
}

// close cancels any pending opening timer and clears the stream spinner when the desk closes.
func (b *inbox) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.opening = false
	if b.settle != nil {
		b.settle.Stop()
	}
	b.mu.Unlock()
	b.answered()
}

// answered clears the stream opening spinner once on the UI loop.
func (b *inbox) answered() {
	if b != nil && b.reading != nil {
		b.reading()
		b.reading = nil
	}
}

func newChat(desk *desk, key string, session *sessionsv1.Session, profile string) *chat {
	kit := desk.kit
	c := &chat{
		desk:     desk,
		kit:      kit,
		markdown: render.NewMarkdown(),
		wheel:    wheel.New(),
		key:      key,
		id:       session.GetId(),
		// Only link conversation ID when stored on the session.
		conversation: cmp.Or(session.GetConversationId(), session.GetId()),
		profile:      cmp.Or(session.GetProfile(), profile),
		title:        session.GetTitle(),
		first:        safeLine(session.GetPreview()),
		folder:       session.GetDirectory(),
		folds:        map[string]bool{},
		follow:       true,
		poke:         make(chan struct{}, 1),
		tookUp:       time.Now(),
	}
	// Resolve relative paths in this session's working directory, falling back to the window's launch folder.
	c.composer = cards.NewComposer(kit.Env.Theme, kit.Env.Keys, "", c.workDir)
	if session.GetId() != "" {
		owner := session.GetOwner()
		live := desk.registry.of(session.GetId())
		switch {
		case session.GetSource() == sessions.SourceKanban:
			c.kanban = true
			c.foreign, c.foreignBy = true, kanbanRunBy
		case owner != nil && owner.GetProcess() != "" && !owner.GetHere():
			c.foreign, c.foreignOwner, c.foreignHolder = true, owner, live.GetHolder()
			c.foreignBy = runBy(owner, c.foreignHolder, desk.host)
		case live != nil && !live.GetMine() && !live.GetShared():
			c.foreign, c.foreignOwner, c.foreignHolder = true, owner, live.GetHolder()
			c.foreignBy = runBy(owner, c.foreignHolder, desk.host)
		}
	}
	// Scope composer history to this window's key.
	c.composer.SessionID = c.Key()
	c.composer.Literal = true
	c.composer.History = kit.History
	c.composer.Hint = c.hint()
	c.composer.OnStop = c.interrupt
	c.composer.Apply = c.take
	// Attach dropped files: images for vision models, other files/directories as @ references.
	c.composer.Drops, c.composer.Mention = true, referenceTo
	// Share pasted image and PDF page storage across windows.
	c.composer.Pasted = agentconfig.Attached()
	c.composer.Pages = func(path, pages string) tea.Cmd { return c.pages(path, pages, "") }
	// Share composer settings (such as stash restoration) from the kit.
	c.composer.Settings = kit.Env.Settings
	return c
}

// hint builds the empty composer placeholder including liner hints.
func (c *chat) hint() string {
	hint := "Message the agent · / for commands"
	// One rotating example per run stands in for the plain prompt once the tips arrive.
	if example := c.kit.Placeholder(); example != "" {
		hint = example + " · / for commands"
	}
	for _, said := range c.hinted {
		hint += " · " + said
	}
	return hint
}

// readHint loads liner hints off the UI thread and updates the prompt if unchanged.
func (c *chat) readHint() tea.Cmd {
	still, liners := c.kit.Still(), c.desk.liners
	c.asked.hint++
	turn := c.asked.hint
	return tui.Reread(c, func() func() bool {
		var said []string
		for _, liner := range liners {
			if liner.Hint != nil {
				if text := liner.Hint(still.Env); text != "" {
					said = append(said, text)
				}
			}
		}
		return func() bool {
			if turn != c.asked.hint || slices.Equal(said, c.hinted) {
				return false
			}
			plain := c.composer.Hint == c.hint()
			c.hinted = said
			if plain {
				c.composer.Hint = c.hint()
			}
			return plain
		}
	})
}

// Title returns the non-empty window title.
func (c *chat) Title() string { return c.nameWith("") }

// Titles returns the full title and a truncated word-boundary fallback for narrow frames.
func (c *chat) Titles() []string {
	full := c.Title()
	if short := firstWords(full, nameWidth); short != "" && short != full {
		return []string{full, short}
	}
	return []string{full}
}

// nameWith resolves the sanitized session title from window title, pending name, server title, first message, or window number.
func (c *chat) nameWith(title string) string {
	return sessionTitle(cmp.Or(safeLine(c.title), safeLine(c.named), safeLine(title)), c.opening(), func() string {
		return "Session " + strconv.Itoa(c.number)
	})
}

// opening returns and caches the first visible user message text in the transcript.
func (c *chat) opening() string {
	if c.first != "" {
		return c.first
	}
	entries := c.log.entries
	if c.scanned > len(entries) {
		c.scanned = 0
	}
	for ; c.scanned < len(entries); c.scanned++ {
		m := entries[c.scanned].message
		if prompted(m) && !m.GetSummary() && !m.GetRemoved() {
			if text := cmp.Or(safeLine(m.GetShown()), safeLine(m.GetText())); text != "" {
				c.first = text
				break
			}
		}
	}
	return c.first
}

// live synthesizes a LiveSession snapshot from the window's local state.
func (c *chat) live() *agentv1.LiveSession {
	state := c.log.state
	started := state.GetStarted()
	if _, known := knownTime(started); !known {
		started = timestamppb.New(c.tookUp)
	}
	return &agentv1.LiveSession{SessionId: cmp.Or(c.id, c.Key()), Busy: c.log.busy, Waiting: len(c.log.approvals) > 0 || c.log.questions != nil,
		Holder: state.GetHolder(), Mine: !c.readOnly(), ParentId: state.GetParentId(), Relation: state.GetRelation(), Title: c.title,
		Started: started, Profile: c.on(), Model: state.GetModel(), ProviderTitle: state.GetProviderTitle(), Failed: c.failedLast(),
		Activity: c.log.activity, ConversationId: c.conversation,
		Directory: cmp.Or(state.GetDirectory(), c.folder, c.kit.Env.WorkDir()), Project: state.GetProject()}
}

// failedLast reports whether the latest reply failed and the session is idle.
func (c *chat) failedLast() bool { return !c.log.busy && c.did.failed.After(c.did.began) }

// knownTime converts a proto Timestamp to time.Time, reporting false when unset or zero.
func knownTime(stamp *timestamppb.Timestamp) (time.Time, bool) {
	if stamp == nil || stamp.GetSeconds() <= 0 || !stamp.IsValid() {
		return time.Time{}, false
	}
	return stamp.AsTime(), true
}

// on returns the session profile, or "" for the active terminal profile.
func (c *chat) on() string { return c.profile }

// Key returns the window key, using the conversation ID once assigned.
func (c *chat) Key() string {
	if c.conversation != "" {
		return "session:" + c.conversation
	}
	return c.key
}

// typedHere reports whether a composer submission originated from this window.
func (c *chat) typedHere(session string) bool {
	return session == c.key || session == c.Key()
}

func (c *chat) Kind() string        { return "Session" }
func (c *chat) Session() string     { return c.id }
func (c *chat) Profile() string     { return c.on() }
func (c *chat) Glyph() string       { return c.kit.Env.Theme.Glyphs.Session }
func (c *chat) Selectable() bool    { return true }
func (c *chat) MinSize() (int, int) { return 40, 10 }

// workDir returns this session's working directory, falling back to the window's launch directory.
func (c *chat) workDir() string {
	if dir := cmp.Or(c.log.state.GetDirectory(), c.folder); dir != "" {
		return dir
	}
	if c.kit != nil && c.kit.Env != nil && c.kit.Env.WorkDir != nil {
		return c.kit.Env.WorkDir()
	}
	return ""
}

// SpaceLabel returns a sanitized project or folder name for the top-bar workspace chip.
func (c *chat) SpaceLabel() string {
	if proj := safeLine(c.log.state.GetProject()); proj != "" {
		return proj
	}
	dir := c.workDir()
	base := filepath.Base(strings.TrimSpace(dir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return safeLine(base)
}

// readOnly reports whether the session is owned by another process, terminal, Kanban task, or the server.
func (c *chat) readOnly() bool {
	if c.kanban {
		return true
	}
	if c.log.state != nil {
		return !c.log.state.GetMine()
	}
	return c.foreign
}

// Hints returns nil because the top bar already displays ctrl+g.
func (c *chat) Hints() []wm.Hint {
	return nil
}

// chatState persists window session metadata across restarts.
type chatState struct {
	Session      string `json:"session,omitempty"`
	Profile      string `json:"profile,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Directory    string `json:"directory,omitempty"`
	Title        string `json:"title,omitempty"`
	Preview      string `json:"preview,omitempty"`
	Source       string `json:"source,omitempty"`
	Process      string `json:"process,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Start        int64  `json:"start,omitempty"`
	Host         string `json:"host,omitempty"`
}

// heldByAnotherLiveProcess reports whether a saved chat card belongs to another live terminal process on this host.
func (d *desk) heldByAnotherLiveProcess(st chatState) bool {
	if st.Process == "" || st.Process == d.processID {
		return false
	}
	if st.Host != "" && d.host != "" && st.Host != d.host {
		return false
	}
	pid := st.PID
	if pid <= 0 {
		if head, _, ok := strings.Cut(st.Process, "-"); ok {
			pid, _ = strconv.Atoi(head)
		}
	}
	if pid <= 0 || pid == os.Getpid() {
		return false
	}
	if st.Start > 0 {
		runs, told := proc.Fares(pid, st.Start)
		if told {
			return runs
		}
	}
	return proc.Running(pid)
}

// State returns persisted session state for the next launch, or nil for empty drafts.
func (c *chat) State() any {
	if c.id == "" {
		return nil
	}
	source := ""
	if c.kanban {
		source = sessions.SourceKanban
	}
	return chatState{
		Session:      c.id,
		Profile:      c.on(),
		Conversation: c.conversation,
		Directory:    cmp.Or(c.log.state.GetDirectory(), c.folder),
		Title:        c.title,
		Preview:      c.opening(),
		Source:       source,
		Process:      c.desk.processID,
		PID:          os.Getpid(),
		Start:        c.desk.processStart,
		Host:         c.desk.host,
	}
}

// SetState restores session identifiers and cached title/preview from saved state before initialization.
func (c *chat) SetState(raw json.RawMessage) error {
	var st chatState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.Session != "" {
		c.id, c.profile, c.conversation = st.Session, cmp.Or(st.Profile, c.profile), cmp.Or(st.Conversation, st.Session)
		c.folder = cmp.Or(st.Directory, c.folder)
		c.kit.Reshown()
		c.title = cmp.Or(st.Title, c.title)
		c.first = cmp.Or(safeLine(st.Preview), c.first)
		if st.Source == sessions.SourceKanban {
			c.kanban, c.foreign, c.foreignBy = true, true, kanbanRunBy
		}
	}
	return nil
}

// rekeyed updates the composer history key, marks the layout dirty, and notifies session watchers.
func (c *chat) rekeyed() {
	c.composer.SessionID = c.Key()
	c.kit.WM.LayoutChanged()
	c.desk.windows++
	if c.kit.Env != nil && c.kit.Env.Send != nil {
		c.kit.ApplyBehind(c.desk.registry.notify)
	}
}

// SweepArea returns the transcript row bounds [top, bottom) for drag-scroll.
func (c *chat) SweepArea() (top, bottom int) { return c.above, c.above + c.shown }

// SweepScroll scrolls the transcript by rows and returns the actual delta.
func (c *chat) SweepScroll(rows int) int {
	before := c.top
	c.scroll(rows)
	return c.top - before
}

// SweepRows returns transcript rows [from, to], counted like window rows, so the rows of SweepArea are the lines shown there and the
// rows beyond it are the lines scrolled out of view.
func (c *chat) SweepRows(from, to int) []wm.Swept {
	rows := make([]wm.Swept, 0, max(to-from+1, 0))
	for y := from; y <= to; y++ {
		i := c.top + y - c.above
		swept := wm.Swept{Span: c.lineRun(i)}
		if i >= 0 && i < len(c.lines) {
			swept.Text = ansi.Strip(c.lines[i].text)
		}
		rows = append(rows, swept)
	}
	return rows
}

// lineRun returns the run of cells that hold text in transcript line i as last laid out: from past its margin to the scrollbar
// rail. A fold header, a picture and a line past either end of the transcript hold none.
func (c *chat) lineRun(i int) wm.Span {
	if i < 0 || i >= len(c.lines) || c.lines[i].fold != "" || c.lines[i].edge {
		return wm.Span{}
	}
	right := c.wide
	if c.barX > 0 {
		right = c.barX
	}
	return wm.Span{From: min(c.lines[i].lead, right), To: right}
}

// Sweeps returns the runs of text in row y of the window as last laid out. The transcript is one column of text, without its
// margins, fold headers, pictures, scrollbar and the widgets over its corners. A panel beside it is a column of its own, and the
// bands and docks above and below are text across the window, short of a dock's scrollbar. The popup and the prompt hold none: the
// prompt selects its own text.
func (c *chat) Sweeps(y int, spans []wm.Span) []wm.Span {
	if y < 0 || y >= c.below || c.onPopup(y) {
		return spans
	}
	if y < c.above || y >= c.above+c.rows {
		from, to := 0, c.cols
		for _, p := range c.laid {
			if left, right, ok := p.scroll.Text(y); ok {
				from, to = left, right
			}
		}
		return append(spans, wm.Span{From: from, To: to})
	}
	if row := y - c.above; row < c.shown {
		if run := c.lineRun(c.top + row); run.From < run.To {
			var held [4]wm.Span
			text := append(held[:0], run)
			if c.desk.front == c {
				c.desk.around.Covered(toolsapp.RegionCorners, row, func(from, to int) { text = wm.Cut(text, from, to) })
			}
			spans = append(spans, text...)
		}
	}
	switch f := &c.flanked; {
	case len(f.rows) == 0:
	case f.gutter > 0:
		if left, right, ok := f.scroll.Text(y); ok {
			spans = append(spans, wm.Span{From: left + toolsapp.FlankPad, To: right})
		}
	case y >= f.top && y < f.bottom:
		spans = append(spans, wm.Span{From: f.at[0], To: c.wide})
	}
	return spans
}

// compactKeys defines session keymap actions for summarizing and external editing.
var compactKeys = []keys.Action{
	{ID: "session.compact", Context: keys.Session, Label: "summarize", Doc: "Summarize older messages to make room, like /compress"},
	{ID: "session.editor", Context: keys.Session, Label: "editor", Doc: "Edit the current draft in your editor, like /prompt"},
}

// CopySelection copies selected composer text.
func (c *chat) CopySelection() (tea.Cmd, bool) {
	if c.readOnly() {
		return nil, false
	}
	return c.composer.CopySelection()
}

// SelectAll selects all text in the composer.
func (c *chat) SelectAll() {
	if !c.readOnly() {
		c.composer.SelectAll()
	}
}

// Answers reports whether the window handles action, restricting read-only sessions to non-mutating actions.
func (c *chat) Answers(action string) bool {
	if c.readOnly() {
		return slices.Contains(readOnlyActions, action) || strings.HasPrefix(action, "session.scroll.")
	}
	return action != "composer.attachments.clear" && action != "session.clone"
}

// readOnlyActions lists actions permitted on read-only sessions.
var readOnlyActions = []string{"session.clone", "session.facts", "session.expand", "session.collapse", "session.thinking", "agent.dock",
	agentsAction}

// Grabs reports whether a pointer press at (x, y) captures drag input instead of starting text selection.
func (c *chat) Grabs(x, y int) bool {
	if c.onPopup(y) || !c.readOnly() && c.composer.Holds(x, y-c.prompt) {
		return true
	}
	if region, rx, ry := c.aroundAt(x, y); region != "" {
		return c.desk.around.Grabs(region, rx, ry)
	}
	if p := c.dockAt(x, y); p != nil {
		return p.scroll.Grabs(x, y)
	}
	if c.flanked.scroll.On(x, y) {
		return c.flanked.scroll.Grabs(x, y)
	}
	y -= c.above
	switch {
	case y < 0 || y >= c.shown || x >= c.wide:
		return false
	case c.onBar(x):
		// The whole rail is the scrollbar's, end caps included, so a press on a cap pages without also starting a sweep.
		return true
	}
	return c.top+y < len(c.lines) && c.lines[c.top+y].fold != ""
}

// onBar reports whether column x is within the transcript scrollbar rail.
func (c *chat) onBar(x int) bool {
	return c.barX > 0 && x >= c.barX && x < c.barX+space.Rail
}

// onPopup reports whether row y is within the completion popup.
func (c *chat) onPopup(y int) bool {
	return c.popShown > 0 && y >= c.popAt && y < c.popAt+c.popShown
}

// Init registers the window with the desk and starts initial loads or stream watching.
func (c *chat) Init() tea.Cmd {
	c.desk.hold(c)
	if c.id == "" {
		return tea.Batch(c.reload(), c.check(), c.readHint(), c.preview())
	}
	return tea.Batch(c.reload(), c.watch(openingWords), c.readHint())
}

// reload fetches slash commands, tools, reasoning display, and splash config off the UI thread.
func (c *chat) reload() tea.Cmd {
	on := c.on()
	c.read = on
	c.asked.profile++
	turn := c.asked.profile
	// Use the session working directory to include project-specific commands.
	folder := cmp.Or(c.folder, c.kit.Env.WorkDir())
	load := tui.Reread(c, func() func() bool {
		ctx := c.kit.Env.Ctx
		// Exclude skills disabled for this surface.
		response, err := c.desk.slash.List(ctx, &slashv1.ListRequest{Profile: on, Surface: "tui", Folder: folder})
		listed, listErr := c.desk.tools.List(ctx, &toolsv1.ListRequest{Profile: on})
		var thinking string
		// Resolve ${NAME} variable references via app.Used.
		if value, err := app.Used(ctx, c.desk.settings, agentconfig.Thinking, on); err == nil {
			yaml.Unmarshal([]byte(value), &thinking)
		}
		return func() bool {
			// Discard stale results if the window switched profiles or issued a newer reload.
			if c.read != on || turn != c.asked.profile {
				return false
			}
			shows := false
			if err == nil {
				c.commands = response.GetCommands()
				// Refresh open command completion popup immediately.
				if c.renamed() {
					shows = true
				}
			}
			if listErr == nil {
				byName := map[string]*toolsv1.Tool{}
				for _, tool := range listed.GetTools() {
					byName[tool.GetName()] = tool
				}
				// Redraw the transcript only when tool display metadata changed.
				if !sameLooks(c.tools, byName) {
					c.toolsRead++
					shows = true
				}
				c.tools = byName
			}
			if c.thinking == "" && thinking != "" {
				c.thinking = thinking
				shows = true
			}
			return shows
		}
	})
	return tea.Batch(load, c.readSplash())
}

// moved reloads profile data if the session profile changed.
func (c *chat) moved() tea.Cmd {
	if c.on() == c.read {
		return nil
	}
	return c.reload()
}

// relocated follows local session directory changes without letting unrelated sessions hijack the window's launch folder.
func (c *chat) relocated() tea.Cmd {
	folder := c.log.state.GetDirectory()
	if folder == "" {
		return nil
	}
	if !c.located {
		c.located = true
		resumed := c.id != "" && c.id == sessions.Resumed(c.kit.Env.Ctx)
		if !c.keptCwd && resumed && sessions.KeepCwd(c.kit.Env.Ctx) {
			c.keptCwd = true
			here := c.kit.Env.WorkDir()
			if here != "" && filepath.Clean(folder) != filepath.Clean(here) && !c.readOnly() {
				c.folder = here
				id, on, epoch := c.id, c.on(), c.epoch
				keep := tui.Async(func() func() tea.Cmd {
					_, err := c.desk.agents.Send(c.kit.Env.Ctx, &agentv1.SendRequest{
						SessionId: id,
						Profile:   on,
						Text:      "/cd " + here,
						Surface:   "tui",
					})
					return func() tea.Cmd {
						if epoch != c.epoch {
							return nil
						}
						if err != nil {
							c.log.note("Could not update session directory to " + here + ". " + strs.Full(err.Error()))
						}
						return c.reload()
					}
				})
				return tea.Batch(c.reload(), keep)
			}
		}
		c.folder = folder
		if filepath.Clean(folder) != filepath.Clean(c.kit.Env.WorkDir()) {
			// Only move the terminal working directory when this session was explicitly resumed via CLI (-r or -c).
			if resumed && (c.desk.front == nil || c.desk.front == c) {
				return tea.Batch(c.reload(), c.moveTo(folder))
			}
			return c.reload()
		}
		return nil
	}
	was := c.folder
	c.folder = folder
	if c.desk.front != nil && c.desk.front != c {
		return nil
	}
	// Use the in-flight target directory as the current location.
	here := cmp.Or(c.toward, c.kit.Env.WorkDir())
	if filepath.Clean(folder) == filepath.Clean(was) {
		return nil
	}
	if filepath.Clean(here) != filepath.Clean(was) {
		return c.reload()
	}
	return tea.Batch(c.reload(), c.moveTo(folder))
}

func (c *chat) moveTo(folder string) tea.Cmd {
	c.toward = folder
	epoch := c.epoch
	return tui.Async(func() func() tea.Cmd {
		local := fsx.IsDir(folder)
		return func() tea.Cmd {
			if c.toward != folder || epoch != c.epoch {
				return nil
			}
			c.toward = ""
			if !local {
				return nil
			}
			if err := c.kit.Move(folder); err != nil {
				c.log.note("Could not change terminal directory to " + folder + ". " + strs.Full(err.Error()))
				return nil
			}
			// Update the relaunch breadcrumb with the new working directory.
			return c.desk.remember(c)
		}
	})
}

// check verifies provider or model-shortcut readiness for empty draft windows.
func (c *chat) check() tea.Cmd {
	on := c.on()
	c.asked.ready++
	turn := c.asked.ready
	return tui.Reread(c, func() func() bool {
		ctx := c.kit.Env.Ctx
		response, err := c.desk.providers.List(ctx, &providerv1.ListRequest{Profile: on})
		var chosen, model string
		var shortcuts map[string]struct {
			BaseURL string `yaml:"base_url"`
		}
		// Resolve ${NAME} variable references.
		get := func(key string, into any) {
			if value, err := app.Used(ctx, c.desk.settings, key, on); err == nil {
				yaml.Unmarshal([]byte(value), into)
			}
		}
		get(agentconfig.Provider, &chosen)
		get(agentconfig.Model, &model)
		get(agentconfig.Aliases, &shortcuts)
		why := ""
		if err == nil {
			why = strandedWhy(response.GetProviders(), chosen)
		}
		// A model shortcut with a custom base_url runs without a profile provider.
		for name, shortcut := range shortcuts {
			if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(model)) && strings.TrimSpace(shortcut.BaseURL) != "" {
				why = ""
			}
		}
		return func() bool {
			// Ignore checks for a profile the window already left.
			if turn != c.asked.ready || c.on() != on || c.stranded == why {
				return false
			}
			c.stranded = why
			return true
		}
	})
}

// strandedWhy returns the provider readiness error message, or "" if ready.
func strandedWhy(providers []*providerv1.Provider, chosen string) string {
	if chosen == "" {
		if slices.ContainsFunc(providers, providerapp.Ready) {
			return ""
		}
		return noProvider
	}
	for _, entry := range providers {
		if entry.GetName() != chosen {
			continue
		}
		if providerapp.Ready(entry) {
			return ""
		}
		// Providers include their own display name in GetWhy().
		return strs.Filled(entry.GetWhy(), entry.GetDisplayName()+" isn't ready, so the agent can't answer.")
	}
	return "The default provider for new sessions is missing from this profile. Type /model to pick another model."
}

// sameLooks reports whether two tool maps have identical rendering metadata.
func sameLooks(before, after map[string]*toolsv1.Tool) bool {
	if len(before) != len(after) {
		return false
	}
	for name, tool := range after {
		was, ok := before[name]
		if !ok || was.GetTitle() != tool.GetTitle() {
			return false
		}
		wd, td := was.GetDisplay(), tool.GetDisplay()
		if wd.GetIcon() != td.GetIcon() || wd.GetViewKind() != td.GetViewKind() || wd.GetViewHint() != td.GetViewHint() ||
			wd.GetSubjectArg() != td.GetSubjectArg() || wd.GetLatestOnly() != td.GetLatestOnly() || wd.GetCarriesTasks() != td.GetCarriesTasks() {
			return false
		}
	}
	return true
}

// whileBusy returns the status line label for an Enter behavior mode, or "" for an unknown mode.
func whileBusy(mode string) string {
	switch mode {
	case agentconfig.BusyQueue:
		return "enter sends it after this reply"
	case agentconfig.BusySteer:
		return "enter adds it to this reply"
	case agentconfig.BusyInterrupt:
		return "enter interrupts the reply with it"
	}
	return ""
}

// effortTitle returns the display label for a reasoning effort level.
func effortTitle(effort string) string { return provider.EffortTitle(effort) }

// status returns the current activity text for the window, or the composer status when idle.
func (c *chat) status() string {
	switch {
	case len(c.log.approvals) > 0:
		return "waiting for your approval"
	case c.log.questions != nil:
		return "waiting for your answers"
	case len(c.errands) > 0:
		return c.errands[0].text
	case safeLine(c.log.activity) != "":
		// Sanitize model-provided tool activity text.
		return safeLine(c.log.activity)
	case c.log.busy && c.outcome != "":
		return "working · " + c.outcome
	case c.log.busy && !c.composer.Empty() && whileBusy(c.log.state.GetBusyInputMode()) != "":
		return "working · " + whileBusy(c.log.state.GetBusyInputMode())
	case c.log.busy:
		return "working"
	}
	return c.composer.Status()
}

// times formats an integer count in plain English.
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return strconv.Itoa(n) + " times"
}

// money formats a dollar amount to two or four decimal places.
func money(dollars float64) string {
	if dollars < 0.01 {
		return fmt.Sprintf("$%.4f", dollars)
	}
	return fmt.Sprintf("$%.2f", dollars)
}

// contextDial formats context usage percentage, token counts, and color style.
func contextDial(state *agentv1.State, share, tokens bool) (string, wm.SegmentStyle) {
	used, limit := state.GetContextUsed(), state.GetContextMax()
	if used <= 0 || limit <= 0 || !share && !tokens {
		return "", wm.Dim
	}
	mark := ""
	if state.GetContextEstimated() {
		mark = "~"
	}
	full := float64(used) / float64(limit)
	style := wm.Good
	switch {
	case full >= 0.8:
		style = wm.Bad
	case full >= 0.5:
		style = wm.Warm
	}
	limitText := compactNumber(float64(limit))
	if marker := state.GetContextMarker(); marker != "" {
		limitText += " " + marker
	}
	size := mark + compactNumber(float64(used)) + "/" + limitText
	switch {
	case !tokens:
		return fmt.Sprintf("%d%% ctx", int(full*100+0.5)), style
	case !share:
		return size + " ctx", style
	}
	return fmt.Sprintf("%d%% (%s)", int(full*100+0.5), size), style
}

// compactNumber formats large counts with k and M suffixes.
func compactNumber(value float64) string {
	scaled := func(v float64, suffix string) string {
		return strings.TrimSuffix(strconv.FormatFloat(math.Round(v*10)/10, 'f', 1, 64), ".0") + suffix
	}
	switch {
	case value >= 999_950:
		return scaled(value/1_000_000, "M")
	case value >= 999.5:
		return scaled(value/1_000, "k")
	}
	return strconv.FormatFloat(math.Floor(value+0.5), 'f', -1, 64)
}

func (c *chat) Contexts() []string {
	// Read-only windows have no composer.
	if c.readOnly() {
		return []string{readOnlyContext, keys.Session}
	}
	// Stash browser intercepts keys ahead of the composer.
	if c.composer.Stashing() {
		return []string{keys.Stash, keys.Session, keys.Text}
	}
	if c.composer.Completing() {
		return []string{keys.Complete, keys.Session, keys.Text}
	}
	// Active vi mode takes precedence over session keys.
	if ctx := c.composer.ViContext(); ctx != "" {
		return []string{ctx, keys.Session, keys.Text}
	}
	return []string{keys.Session, keys.Text}
}

func (c *chat) Cursor() *tea.Cursor {
	if c.readOnly() {
		return nil
	}
	cursor := c.composer.Cursor()
	if cursor != nil {
		cursor.Y += c.prompt
	}
	return cursor
}

func (c *chat) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.ClosedMsg:
		c.epoch++
		// Cancel stream watchers, dock polling, and running liner commands. The session continues remotely.
		if c.stop != nil {
			c.stop()
		}
		if c.size.stop != nil {
			c.size.stop()
		}
		// Forget the laid-out size, so a stream batch or a size ask that reaches the loop after the close reports nothing for a window
		// that is gone.
		c.size.wide, c.size.tall = 0, 0
		c.stopLine()
		return c, c.desk.closed(c)
	case wm.FocusMsg:
		if !msg.Focused {
			var cmds []tea.Cmd
			cmds = append(cmds, c.composer.SetFocus(false))
			if c.desk.front == c {
				c.desk.front = nil
				c.desk.terminal()
				c.desk.restatus()
				if c.desk.display.at == display.StatusTop {
					cmds = append(cmds, c.factsChanged())
				}
			}
			return c, tea.Batch(cmds...)
		}
		was := c.desk.front
		c.unseen, c.desk.front = false, c
		delete(c.desk.fresh, c.id)
		if was != c {
			c.desk.unhide(c.id, c.conversation)
		}
		c.desk.terminal()
		c.desk.restatus()
		cmds := []tea.Cmd{c.composer.SetFocus(true), c.desk.voice.focused(c), c.relocated(), c.desk.remember(c)}
		// When facts live on the top bar, refresh both windows so overflow facts update.
		if was != c && c.desk.display.at == display.StatusTop {
			cmds = append(cmds, c.factsChanged())
			if was != nil {
				cmds = append(cmds, was.factsChanged())
			}
		}
		if c.stranded != "" {
			cmds = append(cmds, c.check())
		}
		return c, tea.Batch(cmds...)
	case wm.ActionMsg:
		// Drop mutating actions for read-only windows.
		if c.readOnly() && !c.Answers(msg.ID) {
			return c, nil
		}
		return c, c.action(msg.ID)
	case tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg:
		// Ignore input events for read-only windows.
		if c.readOnly() {
			return c, nil
		}
		before := c.composer.Value()
		cmd := c.composer.Update(msg)
		return c, tea.Batch(cmd, c.edited(before))
	case cards.ComposerMsg:
		// Deliver async composer results (such as drafts or attachments).
		return c, c.composer.Update(msg)
	case cards.FolderRead:
		// Fulfill pending path completion once the directory read finishes.
		if waited := c.pathsFrom; waited != "" && waited == c.composer.Value() {
			return c, c.paths()
		}
		c.pathsFrom = ""
		return c, nil
	case tea.MouseWheelMsg:
		dir := wheelStep(msg.Button)
		fine := msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0
		now := time.Now()
		// Scroll completion popup or stash list under the pointer.
		if dir != 0 && c.onPopup(msg.Y) {
			if c.popupWheel == nil {
				c.popupWheel = wheel.New()
			}
			step := c.popupWheel.Step(dir, fine, now)
			if step == 0 {
				return c, nil
			}
			if c.composer.Completing() {
				var cmds []tea.Cmd
				took := false
				count := step
				if count < 0 {
					count = -count
				}
				for range count {
					cmd, ok := c.composer.PopupWheel(dir)
					if !ok {
						break
					}
					took = true
					if cmd != nil {
						cmds = append(cmds, cmd)
					}
				}
				if took {
					return c, tea.Batch(cmds...)
				}
			} else if cmd, took := c.composer.PopupWheel(step); took {
				return c, cmd
			}
		}
		// Scroll multi-line composer content under the pointer.
		if dir != 0 && !c.readOnly() && msg.Y >= c.prompt {
			if c.promptWheel == nil {
				c.promptWheel = wheel.New()
			}
			if step := c.promptWheel.Step(dir, fine, now); c.composer.Wheel(msg.X, msg.Y-c.prompt, step) {
				return c, nil
			}
		}
		// Forward wheel events to transcript-adjacent plugin regions.
		if c.aroundMouse(msg) {
			return c, nil
		}
		// Ignore horizontal wheel events.
		if dir == 0 {
			return c, nil
		}
		// Scroll hovered dock or beside-transcript panel using the shared wheel curve.
		var under *toolsapp.Scroller
		var underWheel **wheel.Wheel
		if p := c.dockAt(msg.X, msg.Y); p != nil {
			under, underWheel = &p.scroll, &p.wheel
		} else if c.flanked.scroll.On(msg.X, msg.Y) {
			under, underWheel = &c.flanked.scroll, &c.flanked.wheel
		}
		if under != nil {
			if *underWheel == nil {
				*underWheel = wheel.New()
			}
			if step := (*underWheel).Step(dir, fine, now); step != 0 {
				under.Scroll(step)
			}
			return c, nil
		}
		// Scroll transcript according to configured speed and modifier fineness.
		if step := c.wheel.Step(dir, fine, now); step != 0 {
			c.scroll(step)
		}
	case tea.MouseClickMsg:
		switch y := msg.Y - c.above; {
		case msg.Button != tea.MouseLeft:
		case c.onPopup(msg.Y):
			// Select clicked popup row without passing the click to the transcript.
			before := c.composer.Value()
			cmd, _ := c.composer.PopupClick(msg.X, msg.Y-c.popAt+c.popCut)
			if c.composer.Value() != before {
				return c, tea.Batch(cmd, c.complete(), c.mention(), c.suggestNext())
			}
			return c, cmd
		case c.onFacts(msg.Y):
			// Clicking inline facts opens the full facts panel.
			return c, c.toggleFacts()
		case !c.readOnly() && msg.Y >= c.prompt:
			// Handle send/stop button clicks or start a composer text selection.
			if cmd, took := c.composer.Click(msg.X, msg.Y-c.prompt); took {
				return c, cmd
			}
			if c.composer.Holds(msg.X, msg.Y-c.prompt) {
				c.composer.Press(msg.X, msg.Y-c.prompt)
				c.selecting = true
			}
		case c.aroundMouse(msg):
		case c.dockAt(msg.X, msg.Y) != nil:
			// Clicks on dock rails scroll. Clicks on dock headers open their screens.
			p := c.dockAt(msg.X, msg.Y)
			if !p.scroll.Press(msg.X, msg.Y) && p.onDockHead(msg.Y) && p.open != nil {
				return c, p.open()
			}
		case c.flanked.scroll.On(msg.X, msg.Y):
			c.flanked.scroll.Press(msg.X, msg.Y)
		case y < 0 || y >= c.shown:
		case c.onBar(msg.X):
			c.pressBar(y)
		case c.Grabs(msg.X, msg.Y):
			c.toggle(c.lines[c.top+y].fold)
			c.follow = false
		}
	case tea.MouseMotionMsg:
		switch {
		case c.aroundMouse(msg):
		case c.composer.PopupHeld():
			c.composer.PopupDrag(msg.Y-c.popAt+c.popCut, msg.Button != tea.MouseNone)
		case c.selecting:
			c.composer.Drag(msg.X, msg.Y-c.prompt)
		case c.grip.Holding():
			if at, held := c.grip.Drag(c.bar, msg.Y-c.above, msg.Button != tea.MouseNone); held {
				c.scrollTo(at)
			}
		default:
			pressed := msg.Button != tea.MouseNone
			c.flanked.scroll.Drag(msg.Y, pressed)
			for _, p := range c.laid {
				p.scroll.Drag(msg.Y, pressed)
			}
		}
	case tea.MouseReleaseMsg:
		c.aroundMouse(msg)
		// Release scrollbar grips and end text selection.
		c.composer.Release()
		c.grip.Release()
		c.selecting = false
		c.flanked.scroll.Release()
		for _, p := range c.panes {
			p.scroll.Release()
		}
	case tui.ThemeMsg:
		// Transcript drawings are keyed by theme ID, so theme changes redraw automatically.
		c.composer.SetTheme(c.kit.Env.Theme)
	case keys.ChangedMsg:
		// Rebind composer keys after keymap or vi-mode changes.
		c.composer.Rebind()
	case cards.ShedMsg:
		// Drop cached markdown for old dimensions/themes, or drop all caches under memory pressure.
		c.drawnBefore = markdownAt{}
		if msg.All {
			c.rendered = nil
			c.markGen++
			c.painted.all = true
		}
	case cards.SettingChangedMsg:
		switch msg.Key {
		case cards.TerminalShell:
			return c, c.readHint()
		case agentconfig.Thinking:
			var thinking string
			if yaml.Unmarshal([]byte(msg.Value), &thinking) == nil && thinking != "" {
				c.thinking = thinking
				c.refold(":thinking")
			}
		case agentconfig.Splash:
			// Reload splash config for this window's profile.
			return c, c.readSplash()
		case agentconfig.QuickCommands:
			// Reload commands to pick up profile quick commands.
			return c, c.reload()
		case providerconfig.Key:
			if c.id == "" || c.stranded != "" {
				return c, c.check()
			}
		}
	case cards.SubmitMsg:
		// Reject submissions to read-only windows and display the current owner.
		if c.typedHere(msg.Session) && c.readOnly() {
			c.log.note(c.runBy())
			return c, c.kit.WM.Touch(c)
		}
		if c.typedHere(msg.Session) {
			// Scope attachments and folded display text to this single submission.
			c.images, c.typedAs = mediaOf(msg.Attachments), msg.Shown
			cmd := c.submit(msg.Text)
			c.images, c.typedAs = nil, ""
			return c, cmd
		}
	}
	return c, nil
}

// toggle flips a fold's open/closed state and marks its owning part stale.
func (c *chat) toggle(id string) {
	open, drawn := c.painted.opens[id]
	if !drawn {
		open = c.open(id, c.unfolded(id))
	}
	c.folds[id] = !open
	c.restyle(id)
}

func (c *chat) unfolded(id string) bool {
	if strings.HasSuffix(id, ":thinking") {
		return c.thinking == agentconfig.ThinkingOpen
	}
	if id == "spawn" {
		// Live spawn tree defaults open unless PartSubagents starts folded.
		return c.fold(agentconfig.PartSubagents) != display.FoldFolded
	}
	return c.expanded
}

// refold clears saved fold overrides matching suffixes and forces a full redraw.
func (c *chat) refold(suffixes ...string) {
	for id := range c.folds {
		for _, suffix := range suffixes {
			if strings.HasSuffix(id, suffix) {
				delete(c.folds, id)
			}
		}
	}
	c.painted.all = true
}

func (c *chat) action(id string) tea.Cmd {
	page := max(c.shown-2, 1)
	switch id {
	case "session.scroll.up":
		c.scroll(-page)
	case "session.scroll.down":
		c.scroll(page)
	case "session.scroll.top":
		c.top, c.follow = 0, false
	case "session.scroll.end":
		c.follow = true
	case "session.expand", "session.collapse":
		c.expanded = id == "session.expand"
		c.refold(":call", ":result")
	case "session.thinking":
		if c.thinking == agentconfig.ThinkingOpen {
			c.thinking = agentconfig.ThinkingFolded
		} else {
			c.thinking = agentconfig.ThinkingOpen
		}
		c.refold(":thinking")
	case "session.stop":
		switch {
		case c.composer.Searching() || c.composer.Completing():
			return c.composer.Action(id)
		// First stop TTS playback when idle. Interrupt active replies only afterward.
		case c.desk.voice.hush(c) && !c.log.busy:
			return nil
		case c.replying && c.composer.Empty():
			c.replying, c.composer.Hint = false, c.hint()
			return c.ask()
		case c.typing != nil && c.composer.Empty():
			return c.untype()
		case c.running() != nil && c.composer.Empty():
			return c.stopLine()
		case c.log.busy && !c.replying:
			return c.interrupt()
		case !c.log.busy && c.composer.Empty() && c.id != "":
			return c.escape()
		}
		c.follow = true
	case "agent.yolo":
		return c.yolo()
	case "session.clone":
		return c.clone("", 0, "")
	case "session.facts":
		return c.toggleFacts()
	case "session.model":
		cmd, _ := c.model("")
		return cmd
	case voiceAction:
		return c.desk.voice.toggle(c)
	case "agent.dock":
		c.folded = !c.folded
	case "composer.fold":
		// Toggle the focused paste chip, or toggle sent paste folds when none is focused.
		if cmd, taken := c.composer.TogglePaste(); taken {
			return cmd
		}
		c.foldSent()
	case "session.compact":
		if !c.log.busy && c.id != "" {
			return c.send("/compress")
		}
	case "session.editor":
		cmd, _ := c.compose("")
		return cmd
	case imageAction:
		return c.composer.PasteImage()
	case "complete.start":
		// Complete @ mentions if active, otherwise complete file paths.
		if cmd := c.mention(); cmd != nil {
			return cmd
		}
		return c.paths()
	case "composer.send":
		c.entering = true
		before := c.composer.Value()
		cmd := c.composer.Action(id)
		c.entering = false
		if now := c.composer.Value(); now != before && now != "" && c.composer.ViContext() != keys.ViNormal {
			return tea.Batch(cmd, c.complete(), c.suggestNext())
		}
		return cmd
	default:
		if cmd, ok := c.led(id); ok {
			return cmd
		}
		before := c.composer.Value()
		cmd := c.composer.Action(id)
		return tea.Batch(cmd, c.edited(before))
	}
	return nil
}

// edited triggers command and @ mention completions when prompt text changes in insert mode.
func (c *chat) edited(before string) tea.Cmd {
	if c.composer.Value() == before || c.composer.ViContext() == keys.ViNormal {
		return nil
	}
	return tea.Batch(c.complete(), c.mention(), c.suggestNext())
}

func (c *chat) take(text string, replace int) tea.Cmd {
	typed := []rune(c.composer.Value())
	set := c.composer.SetValue(string(typed[:min(replace, len(typed))]) + text)
	if command, ok := c.command(text); c.entering && replace == 0 && ok && !needsArgument(command.GetUsage()) {
		return tea.Batch(set, c.composer.Send())
	}
	return set
}

// needsArgument reports whether usage has a required <arg> outside optional [...] brackets.
func needsArgument(usage string) bool {
	depth := 0
	for _, r := range usage {
		switch r {
		case '[':
			depth++
		case ']':
			depth = max(depth-1, 0)
		case '<':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

// paths offers file path completions for the trailing prompt word.
func (c *chat) paths() tea.Cmd {
	value := c.composer.Value()
	start := strings.LastIndexAny(value, " \t\n") + 1
	offers, ready, read := c.folders.Offers(c, value[start:], c.workDir(), cards.PathFile, completions)
	if c.pathsFrom = ""; !ready {
		c.pathsFrom = value
		// Show a loading placeholder while directory entries load.
		c.composer.Offer(value, []cards.Offer{{Display: cards.Loading}}, utf8.RuneCountInString(value[:start]))
		return read
	}
	c.composer.Offer(value, offers, utf8.RuneCountInString(value[:start]))
	return read
}

func (c *chat) scroll(rows int) {
	c.scrollTo(c.top + rows)
}

// scrollTo moves the transcript viewport to top and updates auto-follow.
func (c *chat) scrollTo(top int) {
	last := max(len(c.lines)-c.shown, 0)
	c.top = min(max(top, 0), last)
	c.follow = c.top == last
}

// pressBar handles scrollbar cap paging and track/thumb jumps.
func (c *chat) pressBar(y int) {
	page := max(c.shown-2, 1)
	switch hit, at := c.grip.Press(c.bar, y); hit {
	case cards.ScrollPageUp:
		c.scroll(-page)
	case cards.ScrollPageDown:
		c.scroll(page)
	case cards.ScrollJump:
		c.scrollTo(at)
	}
}

// Hover updates scrollbar and popup hover highlights and reports whether any state changed.
func (c *chat) Hover(x, y int) bool {
	row := y - c.above
	changed := c.grip.Hover(c.bar, row, row >= 0 && row < c.shown && c.onBar(x))
	if !c.readOnly() {
		popRow, promptX, promptY := -1, -1, -1
		switch {
		case x < 0:
		case c.onPopup(y):
			popRow = y - c.popAt + c.popCut
		case y >= c.prompt:
			promptX, promptY = x, y-c.prompt
		}
		changed = c.composer.PopupHover(x, popRow) || changed
		changed = c.composer.Hover(promptX, promptY) || changed
	}
	for _, p := range c.laid {
		changed = p.scroll.Hover(x, y) || changed
	}
	changed = c.flanked.scroll.Hover(x, y) || changed
	if c.desk.front == c && !c.desk.around.Empty() {
		region, rx, ry := c.aroundAt(x, y)
		changed = c.desk.around.Hover(region, rx, ry) || changed
	}
	return changed
}

// View lays out top bands, transcript, docks, inline facts, popup, and composer.
func (c *chat) View(w, h int) string {
	// Read-only windows omit the composer and its top gap.
	readOnly := c.readOnly()
	c.composer.Fit(w)
	c.composer.SetBusy(c.log.busy)
	prompt, gap := min(c.composer.Height(), max(h-leastRows, 1)), space.Gap
	if readOnly {
		prompt, gap = 0, 0
	}
	line := lineWidth(w)
	top, bottom := c.around(line)
	// Copy plugin band rows so appended rows do not mutate cached slices.
	top, bottom = slices.Clip(top), slices.Clip(bottom)
	if len(top) > 0 {
		top = append(top, make([]string, space.Gap)...)
	}
	docks := c.dock(w, h)
	dock := stacked(bottom, docks)
	docksEnd := len(dock)
	// Facts that overflow the top edge render as a block above the prompt.
	factsAt := -1
	facts := c.factsBlock(w)
	if len(facts) > 0 {
		if len(dock) > 0 {
			dock = append(dock, make([]string, space.Gap)...)
		}
		factsAt = len(dock)
		dock = append(dock, facts...)
	}
	// Separate docks from the transcript above.
	if len(dock) > 0 {
		dock = append(make([]string, space.Gap), dock...)
	}
	c.rows = max(h-prompt-gap-len(dock)-len(top), 1)
	c.above = len(top)
	c.cols, c.below = w, c.above+c.rows+len(dock)
	c.prompt = c.below + gap
	c.placeDocks(c.above + c.rows + space.Gap + docksEnd - len(docks))
	c.inside.at, c.inside.shown = -1, 0
	if factsAt >= 0 {
		c.inside.at, c.inside.shown = c.above+c.rows+space.Gap+factsAt, len(facts)
	}
	c.bandAt = c.above + c.rows + space.Gap
	// Reserve gutter or bottom band space for beside-transcript plugin panels.
	c.flank(w, c.rows)
	wide, tall := w-c.flanked.gutter, c.rows-c.flanked.band
	c.wide = wide
	c.measured(wide, tall)
	// Shrink visible transcript height to stay above any attached modal sheet.
	c.shown = max(tall-c.kit.WM.SheetRows(c, w, h), 1)
	c.intro.drawn = false
	// Reserve scrollbar rail columns when wide. Empty splash windows use full width.
	inner := wide
	if wide >= cards.ScrollbarWidth {
		inner = wide - space.Rail
	}
	if c.lines = c.paint(inner); len(c.lines) == 0 {
		c.lines, inner = c.welcome(wide), wide
	} else {
		c.intro.leave()
	}
	last := max(len(c.lines)-c.shown, 0)
	if c.follow {
		c.top = last
	}
	c.top = min(c.top, last)
	body := make([]string, c.rows)
	for i := range c.shown {
		if c.top+i < len(c.lines) {
			body[i] = c.lines[c.top+i].text
		}
	}
	body = append(c.cornered(body[:tall], inner), body[tall:]...)
	c.barX = 0
	if inner < wide {
		c.barX = inner
		t := c.kit.Env.Theme
		for i, cell := range c.gutter(t) {
			body[i] = railed(body[i], inner, cell)
		}
	} else {
		// Clear scrollbar grip state when no rail is shown.
		c.grip.Drop()
	}
	body = c.besides(body, wide, tall)
	rows := append(append(top, body...), dock...)
	c.popShown = 0
	if readOnly {
		return strings.Join(rows, "\n")
	}
	if popup := c.composer.Popup(w, len(rows)); len(popup) > 0 {
		c.popShown = min(len(popup), len(rows))
		c.popCut, c.popAt = len(popup)-c.popShown, len(rows)-c.popShown
		rows = cards.OverlayPopup(rows, popup)
	}
	rows = append(rows, make([]string, gap)...)
	return strings.Join(append(rows, c.composer.View(w, prompt)), "\n")
}

// wheelStep returns -1 for wheel up, 1 for wheel down, and 0 for horizontal scroll.
func wheelStep(button tea.MouseButton) int {
	switch button {
	case tea.MouseWheelUp:
		return -1
	case tea.MouseWheelDown:
		return 1
	}
	return 0
}

// leastRows is the minimum vertical rows reserved above the composer.
const leastRows = 3

// lineWidth returns the usable text width inside a w-column pane, excluding the rail when shown.
func lineWidth(w int) int {
	if w >= cards.ScrollbarWidth {
		return w - space.Rail
	}
	return w
}

// railed pads row to inner width and appends the scrollbar cell after the rail gap.
func railed(row string, inner int, cell string) string {
	return render.Fit(row, inner) + strings.Repeat(" ", space.Rail-render.BarWidth) + cell
}

// stacked joins non-empty row blocks with space.Gap spacing.
func stacked(blocks ...[]string) []string {
	var rows []string
	for _, block := range blocks {
		if len(block) == 0 {
			continue
		}
		if len(rows) > 0 {
			rows = append(rows, make([]string, space.Gap)...)
		}
		rows = append(rows, block...)
	}
	return rows
}

// gutter renders the transcript scrollbar column, caching by layout and scroll inputs.
func (c *chat) gutter(t theme.Theme) []string {
	km := c.kit.Env.Keys
	c.bar = c.grip.On(cards.Scrollbar{Height: c.shown, Total: len(c.lines), Offset: c.top, Visible: c.shown, Marks: c.painted.view.turns,
		Up: km.First("session.scroll.up"), Down: km.First("session.scroll.down")})
	now := barDrawing{barAt: barAt{height: c.shown, total: len(c.lines), offset: c.top, laid: c.painted.laid, look: t.ID(), up: c.bar.Up,
		down: c.bar.Down, lit: c.bar.Lit()}}
	if kept := c.barDrawn; kept.column != nil && kept.barAt == now.barAt {
		return kept.column
	}
	now.column = c.bar.Column(t)
	c.barDrawn = now
	return now.column
}

// barAt keys the cached scrollbar column.
type barAt struct {
	height, total, offset, laid int
	look                        theme.ID
	up, down                    string
	lit                         render.ScrollPart
}

// barDrawing caches a rendered scrollbar column.
type barDrawing struct {
	barAt
	column []string
}

func (c *chat) submit(text string) tea.Cmd {
	c.follow = true
	if c.typing != nil {
		typed := c.typing
		c.typing, c.composer.Hint = nil, c.hint()
		return tea.Batch(c.respond(typed.set, typed.question, append(typed.picked, strings.TrimSpace(text))), c.inquire())
	}
	if c.replying {
		request := c.replyTo
		c.replying, c.replyTo, c.composer.Hint = false, "", c.hint()
		return c.decide(request, agentv1.ApprovalScope_APPROVAL_SCOPE_UNSPECIFIED, strings.TrimSpace(text))
	}
	if liner, line, ok := c.desk.liner(text); ok {
		return c.runLine(liner, line)
	}
	// Report locally executed commands to pre_command hooks.
	id, on := c.id, c.on()
	if cmd, ok := c.local(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	if cmd, ok := c.kit.Slash(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	// Treat a standalone voice stop phrase as a voice toggle instead of sending to the model.
	if c.desk.voice.typedStop(c, text) {
		return c.desk.voice.stopped(text)
	}
	if c.editing != nil && !strings.HasPrefix(text, "/") {
		return c.resend(text)
	}
	if c.requeue != "" {
		if !strings.HasPrefix(text, "/") {
			return c.requeued(text)
		}
		c.requeue, c.composer.Hint = "", c.hint()
	}
	return c.send(text)
}

// send dispatches a user message or slash command to the server.
func (c *chat) send(text string) tea.Cmd {
	// Only the server's listing says whether a command runs without a session. This app's own commands and screens are listed in its
	// catalog without that fact, and one that hands its line on, as /model does with an argument, reaches here as a server command.
	if c.id == "" && !c.starting && strings.HasPrefix(strings.TrimSpace(text), "/") {
		if cmd, ok := c.serverCommand(text); ok && !cmd.GetNeedsSession() && !cmd.GetSkill() {
			return c.runCommand(text)
		}
	}
	// Writing to this session claims local terminal ownership.
	request := &agentv1.SendRequest{Text: text, Voice: c.voiced, Surface: "tui", Media: c.images, Shown: c.typedAs}
	if _, command := c.command(text); !command {
		c.wrote(text)
		request.Interrupted = c.desk.voice.cut()
		// Include known commands so the server can suggest similar names for unknown commands.
		if strings.HasPrefix(text, "/") {
			for _, known := range c.catalog() {
				request.Known = append(request.Known, known.GetName())
				request.Known = append(request.Known, known.GetAliases()...)
			}
		}
	}
	return c.post(request)
}

// serverCommand returns the command the server listed under the slash word text starts with, by its name or one of its aliases, found
// the way the server finds the command a line names (slash.Find): in other letter case, or with "_" for "-", too.
func (c *chat) serverCommand(text string) (*slashv1.Command, bool) {
	word, _, _ := slash.Split(strings.TrimSpace(text))
	name, ok := strings.CutPrefix(word, "/")
	if !ok || name == "" {
		return nil, false
	}
	listed := make([]slash.Command, len(c.commands))
	for i, command := range c.commands {
		listed[i] = slash.Command{Name: command.GetName(), Aliases: command.GetAliases()}
	}
	if at := slash.Find(listed, name); at >= 0 {
		return c.commands[at], true
	}
	return nil, false
}

// runCommand runs a sessionless slash command through AgentService.Command and handles its output and UiAction.
func (c *chat) runCommand(text string) tea.Cmd {
	if c.readOnly() {
		c.log.note(c.runBy())
		return nil
	}
	epoch, on, dir := c.epoch, c.on(), c.kit.Env.WorkDir()
	var known []string
	for _, cmd := range c.catalog() {
		known = append(known, cmd.GetName())
		known = append(known, cmd.GetAliases()...)
	}
	running := c.await("Running command...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.agents.Command(c.kit.Env.Ctx, &agentv1.CommandRequest{
			Profile: on,
			Folder:  dir,
			Line:    text,
			Surface: "tui",
			Known:   known,
		})
		return func() tea.Cmd {
			running()
			if epoch != c.epoch {
				return nil
			}
			if err != nil {
				said := unsent(err)
				if refused, ok := refusal(err); ok {
					said = refused
				}
				return c.sentBack(said, text)
			}
			actionCmd, handled := c.handleUiAction(response.GetUiAction())
			if output := strings.TrimSpace(response.GetOutput()); output != "" && !handled {
				c.log.note(safe(output))
			}
			return actionCmd
		}
	})
}

// handleUiAction opens the view, settings section or setting a command asked for, or performs the client action it named, and
// reports whether it did. A command's text answer is complete without the action, so the caller shows the text when it did not.
func (c *chat) handleUiAction(action *slashv1.UiAction) (tea.Cmd, bool) {
	if action == nil {
		return nil, false
	}
	target := strings.TrimSpace(action.GetTarget())
	arg := strings.TrimSpace(action.GetArgument())
	scoped := func() string {
		if strings.HasPrefix(arg, "@") {
			return arg
		}
		return profile.Join(c.menuProfile(), arg)
	}
	switch action.GetKind() {
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW:
		if target == "" {
			break
		}
		switch strings.ToLower(target) {
		case "model", "models":
			return c.model(arg)
		case "queue":
			return c.queue(arg)
		case "subagents", "agents":
			if c.id != "" {
				return c.agents(arg)
			}
			return c.kit.Open(subagentScreen, scoped()), true
		case "resume":
			// The view of /resume and /branch opens the session its argument names, or lists the sessions when it names none.
			return c.resume(arg)
		}
		open := func(screen tui.Screen) tea.Cmd {
			// An extension widget gets the argument as it was typed, the way typing its command hands it over: a profile in front
			// would reach the extension as part of its argument.
			if extensionsapp.Widget(screen.ID) {
				return c.kit.Open(screen.ID, arg)
			}
			return c.kit.Open(screen.ID, scoped())
		}
		for _, screen := range c.kit.Screens() {
			if strings.EqualFold(screen.ID, target) {
				return open(screen), true
			}
		}
		// The server names a view by the name of the command that owns it, and this app may open that view under one of the
		// command's aliases, as /proxy opens the view of /egress.
		for _, name := range c.viewNames(target) {
			for _, screen := range c.kit.Screens() {
				if strings.EqualFold(screen.ID, name) ||
					slices.ContainsFunc(slices.Concat(screen.Slash, screen.Aliases), func(word string) bool { return strings.EqualFold(word, name) }) {
					return open(screen), true
				}
			}
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA:
		if target == "" {
			break
		}
		if strings.EqualFold(target, "tools.mcp") {
			for _, screen := range c.kit.Screens() {
				if screen.ID == "mcp" {
					return c.kit.Open(screen.ID, scoped()), true
				}
			}
		}
		for _, screen := range c.kit.Screens() {
			if screen.Area != "" && strings.EqualFold(screen.Area, target) {
				return c.kit.Open(screen.ID, scoped()), true
			}
		}
		return c.kit.Open(configapp.Settings, profile.Join(c.menuProfile(), target)), true
	case slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING:
		if target != "" {
			return configapp.Alone(c.kit, c.desk.settings, c.menuProfile(), target), true
		}
	case slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION:
		if target == "" {
			break
		}
		line := "/" + strings.TrimPrefix(target, "/")
		if arg != "" {
			line += " " + arg
		}
		// A detail level for one session belongs to the window that sent the command, which the answer may reach after another
		// window took the focus.
		if strings.EqualFold(strings.TrimPrefix(target, "/"), "detail") {
			return c.desk.detailFor(c.kit, c, line, arg), true
		}
		if cmd, ok := c.local(line); ok {
			return cmd, true
		}
		if cmd, ok := c.kit.Slash(line); ok {
			return cmd, true
		}
		for _, screen := range c.kit.Screens() {
			if strings.EqualFold(screen.ID, target) || (screen.Command != "" && strings.EqualFold(screen.Command, target)) {
				return c.kit.Open(screen.ID, scoped()), true
			}
		}
	}
	return nil, false
}

// viewNames returns the words a view named target opens under: target itself first, then the name and aliases of the listed command
// that target names, in listing order.
func (c *chat) viewNames(target string) []string {
	names := []string{target}
	for _, command := range c.commands {
		words := slices.Concat([]string{command.GetName()}, command.GetAliases())
		if !slices.ContainsFunc(words, func(word string) bool { return strings.EqualFold(word, target) }) {
			continue
		}
		for _, word := range words {
			if !slices.ContainsFunc(names, func(name string) bool { return strings.EqualFold(name, word) }) {
				names = append(names, word)
			}
		}
	}
	return names
}

func (c *chat) post(request *agentv1.SendRequest) tea.Cmd {
	if c.starting {
		c.waiting = append(c.waiting, request)
		return nil
	}
	text := request.GetText()
	// Block submissions on read-only windows.
	if c.readOnly() {
		c.log.note(c.runBy())
		return nil
	}
	// Read WorkDir on the UI thread before spawning async work.
	id, epoch, named, profile, left, on, dir := c.id, c.epoch, c.named, c.profile, c.left, c.on(), c.kit.Env.WorkDir()
	c.starting = id == ""
	creating := c.starting
	// Show sending status until the server acknowledges the message.
	words := "Sending..."
	if id == "" {
		words = "Starting a new session..."
	}
	sent := c.await(words)
	return tui.Async(func() func() tea.Cmd {
		ctx := c.kit.Env.Ctx
		var err error
		conversation := ""
		if id == "" {
			request.Left = left
			var response *sessionsv1.CreateResponse
			if response, err = c.desk.sessions.Create(ctx, &sessionsv1.CreateRequest{Directory: dir, Profile: profile}); err == nil {
				id, profile = response.GetSession().GetId(), response.GetSession().GetProfile()
				conversation, on = cmp.Or(response.GetSession().GetConversationId(), id), profile
			}
			if err == nil && named != "" {
				_, err = c.desk.sessions.Rename(ctx, &sessionsv1.RenameRequest{Id: id, Title: named, Profile: profile})
			}
			if err == nil {
				request.ClientEnv, request.ClientHost = c.desk.shell(ctx, profile)
			}
		}
		var sendResp *agentv1.SendResponse
		if err == nil {
			request.SessionId, request.Profile = id, on
			if !c.desk.told(id) {
				request.Launch = c.desk.asked.Launch()
			}
			sendResp, err = c.desk.agents.Send(ctx, request)
		}
		if err == nil {
			// Track the session so exit hooks run when icebath quits.
			c.desk.asked.Hold(id, on)
		}
		return func() tea.Cmd {
			sent()
			if epoch != c.epoch {
				return nil
			}
			var cmds []tea.Cmd
			if c.starting && id != "" {
				c.id, c.conversation, c.profile = id, conversation, profile
				c.kit.Reshown()
				if c.named != "" {
					c.title, c.named = c.named, ""
				}
				c.desk.migrateFamily(c.key, cmp.Or(conversation, id))
				c.rekeyed()
				c.desk.restatus()
				// Watch the new session stream and check for startup notices.
				cmds = append(cmds, c.watch(openingWords), c.desk.hear())
			}
			if err == nil && request.Left != "" {
				c.left = ""
			}
			c.starting = false
			switch {
			case err != nil && refusedFor(err, agentconfig.NeedsModel):
				// Open the Model picker directly when no model is configured, keeping the draft in the composer.
				if c.composer.Empty() {
					cmds = append(cmds, c.composer.SetValue(text))
				}
				cmds = append(cmds, configapp.Alone(c.kit, c.desk.settings, on, agentconfig.Model))
			case err != nil && refusedFor(err, agentconfig.ProviderNotConfigured):
				// Open the providers screen when the provider is unconfigured.
				cmds = append(cmds, c.sentBack(unsent(err), text), c.providersAt(""))
			case err != nil && refusedFor(err, agentconfig.ProviderSignIn):
				// Open provider accounts when re-authentication is required.
				cmds = append(cmds, c.sentBack(unsent(err), text), c.signInAgain(creating))
			case err != nil && (refusedFor(err, agentconfig.ProviderCredentialsExhausted) || refusedFor(err, agentconfig.ProviderRateLimited)):
				// Keep the unsent draft in the composer on billing or rate-limit errors.
				cmds = append(cmds, c.sentBack(unsent(err), text))
			case err != nil:
				said := unsent(err)
				if refused, ok := refusal(err); ok {
					said = refused
				}
				cmds = append(cmds, c.sentBack(said, text))
			case sendResp.GetUiAction() != nil:
				if actionCmd, _ := c.handleUiAction(sendResp.GetUiAction()); actionCmd != nil {
					cmds = append(cmds, actionCmd)
				}
			}
			waiting := c.waiting
			c.waiting = nil
			for _, next := range waiting {
				cmds = append(cmds, c.post(next))
			}
			return tea.Batch(cmds...)
		}
	})
}

// refusal extracts the error message for FailedPrecondition refusals.
func refusal(err error) (string, bool) {
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		return "", false
	}
	return lang.Reason(err), true
}

// refusedFor reports whether err contains a Connect error detail matching why.
func refusedFor(err error, why string) bool {
	var refused *connect.Error
	if !errors.As(err, &refused) {
		return false
	}
	return slices.ContainsFunc(refused.Details(), func(detail *connect.ErrorDetail) bool { return detail.Type == why })
}

// unsent formats the error notice for a rejected message.
func unsent(err error) string {
	return "**Could not send your message.** " + strs.Sentence(lang.Reason(err))
}

// sentBack logs the failure notice and restores text into the composer if empty.
func (c *chat) sentBack(said, text string) tea.Cmd {
	if !c.composer.Empty() {
		c.log.note(said)
		return nil
	}
	c.log.note(said + " Restored to the message box.")
	return c.composer.SetValue(text)
}

// providersAt opens the providers screen, optionally focusing a specific provider's accounts.
func (c *chat) providersAt(name string) tea.Cmd {
	at := ""
	if name != "" {
		at = providerapp.LoginsOf + name
	}
	return c.kit.Open(providerapp.Screen, profile.Join(c.menuProfile(), at))
}

// signInAgain opens the session provider's accounts screen once state is available.
func (c *chat) signInAgain(creating bool) tea.Cmd {
	if creating || c.log.state == nil {
		c.signInFor = c.conversation
		return nil
	}
	return c.providersAt(c.log.state.GetProvider())
}

// signInSheet prompts to re-authenticate when the primary provider and fallback both fail.
type signInSheet struct {
	limitSheet
	provider string
}

func (q *signInSheet) Title() string { return "Sign in again" }
func (q *signInSheet) Key() string   { return q.chat.key + ":signin" }

// Update dismisses the sign-in sheet on close and delegates other events to limitSheet.
func (q *signInSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if action, ok := msg.(wm.ActionMsg); ok && action.ID == "palette.close" {
		return q, q.chat.dropSignIn()
	}
	return q, q.update(msg)
}

// offerSignIn attaches a re-authentication prompt when the primary provider fails auth and its fallback fails.
func (c *chat) offerSignIn(event *agentv1.SignIn) tea.Cmd {
	at := strings.TrimSpace(event.GetProvider())
	if c.readOnly() || at == "" {
		return nil
	}
	title := cmp.Or(safeLine(event.GetProviderTitle()), safeLine(at))
	intro := title + " needs you to sign in again."
	if why := safeLine(event.GetWhy()); why != "" {
		intro += " Sign-in failed: " + strs.Sentence(why)
	}
	if fallback := safeLine(event.GetFallback()); fallback != "" {
		intro += " Fallback " + fallback + " also failed."
	}
	q := &signInSheet{limitSheet: limitSheet{chat: c, intro: intro}, provider: at}
	q.acts = []loginAction{{"Sign in to " + title, "Open " + title + " accounts to sign in again", "sign in", func() tea.Cmd {
		return tea.Batch(c.dropSignIn(), c.providersAt(at))
	}}}
	before := c.dropSignIn()
	c.signIn = q
	return tea.Batch(before, c.kit.WM.Attach(c, q))
}

// dropSignIn dismisses the active sign-in sheet.
func (c *chat) dropSignIn() tea.Cmd {
	if c.signIn == nil {
		return nil
	}
	sheet := c.signIn
	c.signIn = nil
	return c.kit.WM.DismissCard(sheet)
}

// failureSheet displays reply failure details and actionable recovery options.
type failureSheet struct {
	limitSheet
	provider string
}

func (q *failureSheet) Title() string { return "Reply failed" }
func (q *failureSheet) Key() string   { return q.chat.key + ":failure" }

// Update dismisses the failure sheet on close and delegates other events to limitSheet.
func (q *failureSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if action, ok := msg.(wm.ActionMsg); ok && action.ID == "palette.close" {
		return q, q.chat.dropFailure()
	}
	return q, q.update(msg)
}

// Credential repair modes matching Failure.auth.
const (
	fixSignIn = string(provider.AuthOAuth)
	fixKey    = string(provider.AuthAPIKey)
)

// showFailure attaches a recovery sheet for a failed reply unless already covered by sign-in or limit sheets.
func (c *chat) showFailure(event *agentv1.Failure) tea.Cmd {
	at := strings.TrimSpace(event.GetProvider())
	layer, code := event.GetLayer(), strings.TrimSpace(event.GetCode())
	limited := layer == agentfailure.LayerBilling || code == string(provider.ReasonRateLimit) || code == string(provider.ReasonUpstreamRateLimit)
	switch {
	case c.readOnly():
		return nil
	case c.signIn != nil && layer == agentfailure.LayerAuth && c.signIn.provider == at:
		return c.dropFailure()
	case c.limit != nil && limited && c.limitFor == at:
		return c.dropFailure()
	}
	kit, now := c.kit, time.Now()
	title := cmp.Or(safeLine(event.GetProviderTitle()), safeLine(at))
	who := cmp.Or(title, "The provider")
	model := safeLine(event.GetModel())
	intro := "The reply failed."
	switch {
	case model != "" && title != "":
		intro = "The reply on " + model + " at " + title + " failed."
	case model != "":
		intro = "The reply on " + model + " failed."
	case title != "":
		intro = "The reply at " + title + " failed."
	}
	label, labeled := agentfailure.Label(provider.Reason(code))
	session := "the session"
	gloss := agentfailure.Gloss(code, session, session+"'s")
	switch said := safeLine(event.GetMessage()); {
	case said != "":
		intro += " " + strs.Full(said)
	case labeled:
		intro += " " + label
	case gloss != "":
		intro = strings.TrimSuffix(intro, ".") + " because " + gloss + "."
	default:
		intro += " " + layerWords(layer, title)
	}
	reset, hasReset := knownTime(event.GetResets())
	future := hasReset && reset.After(now)
	if future {
		intro += " " + who + " takes requests again at " + clockAt(reset, now) + "."
	} else if hasReset && limited {
		intro += " The limit at " + who + " reset at " + clockAt(reset, now) + "."
	}
	if env := safeLine(event.GetKeyEnv()); env != "" && event.GetAuth() == fixKey {
		intro += " The key is read from " + env + "."
	}
	if !event.GetRetryable() {
		intro += " Sending it again fails the same way until this is fixed."
	}
	q := &failureSheet{limitSheet: limitSheet{chat: c, intro: intro}, provider: at}
	// Actions that navigate or run commands dismiss the sheet. Wait actions keep it open until the server responds.
	act := func(label, does, verb string, run func() tea.Cmd) {
		q.acts = append(q.acts, loginAction{label, does, verb, func() tea.Cmd { return tea.Batch(c.dropFailure(), run()) }})
	}
	line := func(text string) func() tea.Cmd { return func() tea.Cmd { return c.commandLine(text) } }
	accounts := func() tea.Cmd { return c.providersAt(at) }
	// Offer scheduled retry first when a future reset time is known.
	if future && limited && at != "" && event.GetRetryable() {
		when := clockAt(reset, now)
		id, on, epoch := c.id, c.on(), c.epoch
		q.acts = append(q.acts, loginAction{"Send it again at " + when, "Retry your last message once " + who + " takes requests again", "wait",
			func() tea.Cmd {
				due := !time.Now().Before(reset)
				return tui.Async(func() func() tea.Cmd {
					response, err := c.desk.agents.WaitAccount(kit.Env.Ctx, &agentv1.WaitAccountRequest{SessionId: id, Provider: at, Now: due, Profile: on})
					return func() tea.Cmd {
						if epoch != c.epoch || id != c.id {
							return nil
						}
						switch {
						case err != nil:
							q.running, q.note = false, lang.Reason(err)
							return nil
						case response.GetState() == "retried":
							c.log.note("Retrying last message.")
							return c.dropFailure()
						case response.GetState() != "armed":
							q.running, q.note = false, who+" no longer reports a reset time. Retry your message now or pick another model."
							return nil
						}
						if retryAt, ok := knownTime(response.GetRetryAt()); ok {
							c.log.note("Retrying last message at " + clockAt(retryAt, time.Now()) + ".")
						} else {
							c.log.note("Retrying last message at " + when + ".")
						}
						return c.dropFailure()
					}
				})
			}})
	}
	if event.GetRetryable() {
		act("Send it again", "Send your last message again for a new reply", "retry", line("/retry"))
	}
	switch layer {
	case agentfailure.LayerAuth:
		switch {
		case at == "":
			act("Connect a provider", "Open the providers and connect one", "connect", func() tea.Cmd { return c.providersAt("") })
		case event.GetAuth() == fixSignIn:
			act("Sign in to "+title+" again", "Open "+title+" accounts to sign in", "sign in", accounts)
		default:
			act("Change the key for "+title, "Open "+title+" accounts to update the API key", "change key", accounts)
		}
	case agentfailure.LayerBilling:
		if at != "" {
			act("Add credit or an account", "Open "+title+" accounts to add credit or another account", "accounts", accounts)
		}
	case agentfailure.LayerEndpoint:
		if at != "" {
			act("Check "+title, "Open "+title+" to check its server address", "check", accounts)
		}
	case agentfailure.LayerDisk, agentfailure.LayerGateway:
		act("Check icebath", "Run /doctor to check storage and the server", "check", line("/doctor"))
	}
	switch provider.Reason(code) {
	case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge:
		act("Summarize the session", "Summarize older messages to make room, like /compress", "summarize", line("/compress"))
		act("Start a new session", "Open a new window with a new session and keep this one", "new", line("/new"))
	case provider.ReasonReasoningConfig:
		act("Choose the reasoning effort", "Pick an effort the provider offers for this model", "effort", line("/reasoning"))
	}
	if code == codeInvalidProvider && at != "" {
		act("Open the providers", "See the providers this profile has", "providers", func() tea.Cmd { return c.providersAt("") })
	}
	// Local disk and gateway failures cannot be fixed by switching models.
	if layer != agentfailure.LayerDisk && layer != agentfailure.LayerGateway {
		act("Pick another model", "Choose this session's model", "model", line("/model"))
	}
	before := c.dropFailure()
	c.failing = q
	return tea.Batch(before, kit.WM.Attach(c, q))
}

// codeInvalidProvider identifies failures caused by a missing profile provider.
const codeInvalidProvider = "invalid_provider"

// layerWords returns a fallback failure message based on the failure layer.
func layerWords(layer, title string) string {
	switch layer {
	case agentfailure.LayerDisk:
		return "The session storage disk is full. Free some disk space."
	case agentfailure.LayerStreaming:
		return "The connection dropped while streaming the reply."
	case agentfailure.LayerEndpoint:
		if title == "" {
			return "Could not reach the configured server address."
		}
		return "Could not reach the configured server address for " + title + "."
	case agentfailure.LayerAuth:
		return cmp.Or(title, "The provider") + " did not accept the account."
	case agentfailure.LayerBilling:
		if title == "" {
			return "The account has no credit or usage left."
		}
		return "The account at " + title + " has no credit or usage left."
	case agentfailure.LayerGateway:
		return "Internal icebath error while running the reply."
	}
	return cmp.Or(title, "The provider") + " did not answer."
}

// dropFailure dismisses the active failure sheet.
func (c *chat) dropFailure() tea.Cmd {
	if c.failing == nil {
		return nil
	}
	sheet := c.failing
	c.failing = nil
	return c.kit.WM.DismissCard(sheet)
}

// commandLine executes a slash command locally, via a screen, or on the server and notifies pre_command hooks.
func (c *chat) commandLine(text string) tea.Cmd {
	id, on := c.id, c.on()
	if cmd, ok := c.local(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	if cmd, ok := c.kit.Slash(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	return c.send(text)
}

// clockAt formats a local timestamp relative to today (time only, weekday, or date).
func clockAt(at, now time.Time) string {
	at = at.Local()
	now = now.In(at.Location())
	day := func(t time.Time) time.Time {
		year, month, date := t.Date()
		return time.Date(year, month, date, 0, 0, 0, 0, time.UTC)
	}
	switch days := day(at).Sub(day(now)) / (24 * time.Hour); {
	case days == 0:
		return at.Format("15:04")
	case days > 0 && days < 7:
		return at.Format("Monday 15:04")
	case at.Year() == now.Year():
		return at.Format("Jan 2 15:04")
	}
	return at.Format("Jan 2 2006 15:04")
}

// failed formats a mutation failure notice, returning refusal details directly on FailedPrecondition.
func failed(what string, err error) string {
	if refused, ok := refusal(err); ok {
		return refused
	}
	return "**" + what + "** " + strs.Sentence(lang.Reason(err))
}

// runBy returns the owner description for a read-only window.
func (c *chat) runBy() string {
	if c.kanban {
		return kanbanRunBy
	}
	if c.log.state == nil && c.foreignBy != "" {
		return c.foreignBy
	}
	return runBy(c.log.state.GetOwner(), c.log.state.GetHolder(), c.desk.host)
}

func (c *chat) interrupt() tea.Cmd {
	id, on := c.id, c.on()
	if id == "" || c.readOnly() {
		return nil
	}
	// Naming the turn the window shows keeps a stop from ending a reply that started after it.
	turn := c.log.turn
	stopping := c.await("Stopping the reply...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.agents.Stop(c.kit.Env.Ctx, &agentv1.StopRequest{SessionId: id, Profile: on, TurnId: turn})
		return func() tea.Cmd {
			stopping()
			if err != nil {
				c.log.note(failed("Could not stop the reply.", err))
			}
			return nil
		}
	})
}

// clone branches the session into a new locally owned session and replaces this window.
func (c *chat) clone(title string, before int64, text string) tea.Cmd {
	id, on := c.id, c.on()
	if id == "" {
		return nil
	}
	cloning := c.await("Cloning the session...")
	return tui.Async(func() func() tea.Cmd {
		response, err := c.desk.sessions.Branch(c.kit.Env.Ctx, &sessionsv1.BranchRequest{Id: id, Title: title, Before: before, Profile: on,
			Source: "tui"})
		return func() tea.Cmd {
			cloning()
			if err != nil {
				c.log.note("**Could not clone session.** " + strs.Sentence(lang.Reason(err)))
				return nil
			}
			if cloned := response.GetSession(); cloned != nil && cloned.GetId() != "" {
				c.desk.owned[cloned.GetId()] = true
				if conv := cloned.GetConversationId(); conv != "" {
					c.desk.owned[conv] = true
				}
			}
			return c.desk.swap(c, response.GetSession(), text)
		}
	})
}

// watch opens a Watch stream for the session and batches incoming events off the UI thread.
func (c *chat) watch(reading string) tea.Cmd {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	done := make(chan struct{})
	c.stop = stop
	c.watchDone = done
	c.dialing++
	id, epoch, on := c.id, c.epoch, c.on()
	afterSeq, hasSeq, streamEpoch := c.lastSeq, c.hasSeq, c.streamEpoch
	c.followed(id)
	go c.docking(ctx, on, epoch)
	c.box.answered()
	box := &inbox{reading: c.await(reading), opening: true}
	c.box = box
	// Refresh only this chat window for incoming stream events.
	send := func() { c.kit.ApplyTo(c, func() tea.Cmd { return c.intake(epoch, box) }) }
	return tea.Batch(c.desk.remember(c), func() tea.Msg {
		defer close(done)
		req := &agentv1.WatchRequest{SessionId: id, Profile: on}
		if hasSeq && streamEpoch != "" {
			req.AfterSequence = afterSeq
			req.Epoch = streamEpoch
		}
		stream, err := c.desk.agents.Watch(ctx, req)
		if err == nil {
			defer stream.Close()
		}
		seenStart := false
		for err == nil {
			var response *agentv1.WatchResponse
			if response, err = stream.Receive(); err == nil {
				switch cursor := response.GetCursor(); {
				case response.GetContinued() != "" && !seenStart:
					box.keep(watched{response: response}, send)
				case cursor != nil && !seenStart:
					seenStart = true
					if cursor.GetResumed() {
						box.keep(watched{response: response}, send)
						box.resume(send)
					} else {
						box.keep(watched{response: response, replay: true}, send)
					}
				case cursor != nil:
					box.keep(watched{response: response, replay: !cursor.GetResumed()}, send)
				case !seenStart:
					seenStart = true
					box.keep(watched{response: response, replay: true}, send)
				default:
					box.keep(watched{response: response}, send)
				}
			}
		}
		// Deliver stream termination unless canceled intentionally by the window.
		if ctx.Err() == nil {
			box.end(err, send)
		}
		return nil
	})
}

// intake processes buffered Watch events since the last frame and handles stream termination.
func (c *chat) intake(epoch int, box *inbox) tea.Cmd {
	events, ended, err := box.take()
	if len(events) > 0 || ended {
		box.answered()
	}
	if len(events) > 0 {
		c.redials = 0
	}
	cmds := make([]tea.Cmd, 0, len(events)+2)
	inward := true
	opening := slices.ContainsFunc(events, func(e watched) bool { return e.replay })
	heardBusy := false
	for _, event := range events {
		cmds = append(cmds, c.received(epoch, event.response, event.replay, opening))
		inward = inward && within(event.response)
		if _, ok := event.response.GetEvent().(*agentv1.WatchResponse_Busy); ok {
			heardBusy = true
		}
	}
	if opening && epoch == c.epoch {
		cmds = append(cmds, c.opened(epoch, heardBusy, box.whole()))
		inward = false
	}
	// Refresh docks when an idle session receives an event.
	if len(events) > 0 && !c.log.busy {
		c.nudge()
	}
	if ended {
		cmds = append(cmds, c.dropped(epoch, err))
		inward = false
	}
	// The events may have opened the session or handed it to this window, which then owes the server its size.
	cmds = append(cmds, c.resize())
	// Repaint all cards when an event updates shared session state.
	if !inward {
		c.kit.WM.Repaint()
	}
	return tea.Batch(cmds...)
}

// within reports whether a stream event only affects this window's content.
func within(response *agentv1.WatchResponse) bool {
	switch response.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta, *agentv1.WatchResponse_Progress, *agentv1.WatchResponse_Activity, *agentv1.WatchResponse_Message,
		*agentv1.WatchResponse_Notice, *agentv1.WatchResponse_Stopped, *agentv1.WatchResponse_ExtensionEvent:
		return true
	}
	return false
}

// opened reconciles window state after the initial Watch stream replay completes.
func (c *chat) opened(epoch int, heardBusy, whole bool) tea.Cmd {
	var cmds []tea.Cmd
	// Fall back to the server registry when an initial batch was cut off by openingMost.
	live := c.desk.registry.of(c.id)
	if !heardBusy && c.log.busy && (whole || !live.GetBusy()) {
		cmds = append(cmds, c.received(epoch, &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Busy{Busy: false}}, false, false))
	}
	if live != nil && c.log.busy {
		c.log.activity = live.GetActivity()
	}
	if (len(c.log.approvals) > 0 || c.log.questions != nil) && c.freshWait() {
		cmds = append(cmds, c.kit.Attend(c.attention(tui.WaitsOnYou, c.desk.works.bellQuestion)))
	}
	c.desk.restatus()
	return tea.Batch(append(cmds, c.reconcile(), c.ticking())...)
}

// received applies a single WatchResponse event to the transcript and window state.
func (c *chat) received(epoch int, response *agentv1.WatchResponse, replay, opening bool) tea.Cmd {
	if epoch != c.epoch {
		return nil
	}
	if cursor := response.GetCursor(); cursor != nil {
		prevEpoch := c.streamEpoch
		c.streamEpoch = cursor.GetEpoch()
		switch {
		case cursor.GetEpoch() == "":
			c.lastSeq, c.hasSeq = 0, false
		case !cursor.GetResumed() || prevEpoch != cursor.GetEpoch() || !c.hasSeq:
			c.lastSeq, c.hasSeq = cursor.GetSequence(), true
		}
	} else if seq := response.GetSequence(); seq > 0 {
		if !replay && !opening && c.hasSeq && seq <= c.lastSeq {
			return nil
		}
		c.lastSeq, c.hasSeq = seq, true
	} else if !c.hasSeq {
		c.lastSeq, c.hasSeq = 0, true
	}
	var kept tea.Cmd
	if replay {
		c.log.replay()
		kept = c.keptLines(epoch)
	}
	busy := c.log.busy
	waited := len(c.log.approvals) > 0 || c.log.questions != nil
	mine := !c.readOnly()
	name := c.Title()
	taken := c.log.apply(response)
	if ext := response.GetExtensionEvent(); ext != nil {
		c.applyExtensionEvent(ext)
	}
	c.noted(response, replay || opening, busy)
	var cmds []tea.Cmd
	if state := response.GetState(); state != nil {
		// Track session profile and conversation ID updates.
		if on := state.GetProfile(); on != "" && on != c.profile {
			c.profile = on
			c.kit.Reshown()
		}
		if conversation := state.GetConversationId(); conversation != "" && conversation != c.conversation {
			c.conversation = conversation
			c.rekeyed()
		}
		// Open provider accounts if a pre-state message failed auth.
		if due := c.signInFor; due != "" {
			c.signInFor = ""
			if due == c.conversation {
				cmds = append(cmds, c.providersAt(state.GetProvider()))
			}
		}
		// Persist draft stash only while this window owns the session.
		cmds = append(cmds, c.stashIn(), c.fastClosing(), c.countAccounts(state.GetProvider()))
		if c.desk.front == c && c.desk.display.at == display.StatusTop {
			c.desk.restatus()
		}
	}
	if !replay && !opening {
		// Stream new reply text to TTS when enabled.
		c.desk.voice.reply(c, response, busy, c.log.busy)
	}
	// Update the open queue modal when queue state changes.
	if response.GetQueue() != nil && c.board != nil && c.board.id == c.id {
		c.board.follow(c.log.queued)
	}
	if title := response.GetTitle(); title != "" && title != c.title {
		c.title = title
	}
	// Follow context compression continuations to the new session ID.
	if next := response.GetContinued(); next != "" && next != c.id {
		c.id = next
		c.kit.Reshown()
		c.streamEpoch, c.lastSeq, c.hasSeq = "", 0, false
		c.followed(next)
		c.rekeyed()
		cmds = append(cmds, c.desk.remember(c))
	}
	if c.quiet && response.GetRewind() != nil {
		c.quiet, taken = false, ""
	}
	// Update notifications, token counters, and tips.
	cmds = append(cmds, c.worked(response, replay || opening, busy, waited), c.tipLongTool(response, replay || opening),
		c.tipBusy(response, replay || opening))
	c.focusCount(response, replay || opening)
	if response.GetRewind() != nil {
		c.folds = map[string]bool{}
	}
	if event := response.GetSubagent(); event != nil {
		if !replay && c.relists(event) {
			cmds = append(cmds, c.delegationLimits())
		}
		if tree := c.spawn.apply(event); tree != nil {
			cmds = append(cmds, c.saveTree(tree))
		} else if !c.log.busy {
			if tree := c.spawn.maybeFinish(c.id); tree != nil {
				cmds = append(cmds, c.saveTree(tree))
			}
		}
		c.tree.refresh()
		cmds = append(cmds, c.ticking())
	}
	// Account limit and sign-in sheets supersede generic failure cards for the same provider.
	if event := response.GetExhausted(); event != nil && !replay {
		c.limitFor = event.GetProvider()
		if c.failing != nil && c.failing.provider == event.GetProvider() {
			cmds = append(cmds, c.dropFailure())
		}
		cmds = append(cmds, c.exhausted(event))
	}
	if event := response.GetSignIn(); event != nil && !replay {
		cmds = append(cmds, c.offerSignIn(event))
	}
	if event := response.GetFailure(); event != nil && !replay {
		cmds = append(cmds, c.showFailure(event))
	}
	// Sanitize recalled message text for composer display.
	if taken != "" && c.composer.Empty() {
		cmds = append(cmds, c.composer.SetValue(safe(taken)))
	}
	// Clear stale recovery cards when a new reply starts.
	if !busy && c.log.busy {
		c.spawn.closing = false
		cmds = append(cmds, c.dropFailure(), c.dropLimit(), c.dropSignIn())
	}
	if busy != c.log.busy {
		c.working.Store(c.log.busy)
		c.nudge()
		c.desk.restatus()
	}
	if busy && !c.log.busy {
		c.unseen, c.answered = c.kit.Focused() != wm.Card(c), time.Now()
		// Reload commands in case the turn enabled project extensions.
		cmds = append(cmds, c.desk.remember(c), c.reload())
		// Archive completed spawn trees for /replay once all subagents finish.
		if tree := c.spawn.finish(c.id); tree != nil {
			cmds = append(cmds, c.saveTree(tree))
			c.tree.refresh()
		}
		// Refresh delegation limits if waiting subagents may have resumed or timed out.
		if len(c.limits.GetWaiting()) > 0 {
			cmds = append(cmds, c.delegationLimits())
		}
		// Refresh context files in the open facts panel.
		if c.panel != nil {
			cmds = append(cmds, c.panel.readFiles())
		}
	}
	// Update the top bar and terminal title/status on activity or title changes.
	waits := len(c.log.approvals) > 0 || c.log.questions != nil
	if !waited && waits {
		c.desk.unhide(c.id, c.conversation)
	}
	named := c.Title() != name
	if waited != waits || named {
		c.desk.restatus()
	}
	if c.desk.front == c && (busy != c.log.busy || waited != waits || named) {
		c.desk.terminal()
	}
	// Drop pending interactive prompts if the window becomes read-only.
	if mine != !c.readOnly() {
		if c.readOnly() {
			c.desk.forget(c.id, c.conversation)
		}
		c.desk.restatus()
		if c.readOnly() {
			c.unedit()
			c.typing, c.replying, c.replyTo, c.requeue = nil, false, "", ""
			c.composer.Hint = c.hint()
			cmds = append(cmds, c.dropFailure(), c.dropLimit(), c.dropSignIn())
		}
	}
	return tea.Batch(append(cmds, kept, c.ask(), c.inquire(), c.moved(), c.relocated())...)
}

// applyExtensionEvent renders <extension>.message events with in-place edits and leaves unknown events silent. An edit replaces the
// text where the message stands, however it arrives, so the notes after it keep their places.
func (c *chat) applyExtensionEvent(event *agentv1.ExtensionEvent) {
	if event == nil {
		return
	}
	isMessage := event.GetEvent() == "message" || strings.HasSuffix(event.GetName(), ".message")
	if !isMessage {
		return
	}
	ext := strings.TrimSpace(event.GetExtension())
	if ext == "" {
		ext = strings.TrimSuffix(strings.TrimSpace(event.GetName()), ".message")
	}
	fields := event.GetPayload().GetFields()
	id := strings.TrimSpace(fields["id"].GetStringValue())
	text := fields["text"].GetStringValue()
	edited := fields["edited"].GetBoolValue()
	if strings.TrimSpace(text) == "" && !edited {
		return
	}
	header := cmp.Or(safeLine(ext), "Extension")
	if edited {
		header += " (edited)"
	}
	body := strings.TrimSpace(safe(text))
	formatted := "**" + header + "**"
	if body != "" {
		formatted += "\n\n" + body
	}
	key := ext + "\x00" + id
	if id != "" {
		if idx, ok := c.extMsgs[key]; ok && idx >= 0 && idx < len(c.log.asides) {
			c.log.asides[idx].text = formatted
			if c.painted.stale == nil {
				c.painted.stale = map[part]bool{}
			}
			c.painted.stale[part{kind: partAside, index: idx}] = true
			return
		}
	}
	c.log.note(formatted)
	if id != "" {
		if c.extMsgs == nil {
			c.extMsgs = map[string]int{}
		}
		c.extMsgs[key] = len(c.log.asides) - 1
	}
}

// dropped handles Watch stream termination and schedules reconnection with exponential backoff.
func (c *chat) dropped(epoch int, err error) tea.Cmd {
	if epoch != c.epoch {
		return nil
	}
	if c.desk != nil && (c.desk.ending[c.id] || (c.conversation != "" && c.desk.ending[c.conversation])) {
		return nil
	}
	// Replace missing sessions with a fresh draft window and show an explanatory notice.
	if connect.CodeOf(err) == connect.CodeNotFound {
		next := c.desk.start(nil, c.on())
		if c.log.state == nil {
			next.log.note("This window's session is not on this server.")
		} else {
			next.log.note("This window's session was deleted.")
		}
		return c.kit.WM.Replace(c, next)
	}
	// Show reconnecting status until the stream responds or the window closes.
	if c.box != nil {
		c.box.answered()
		c.box.reading = c.await(reconnectWords)
	}
	// Exponential backoff up to reconnectMost, resetting immediately on system wake.
	wait := min(reconnect<<min(c.redials, 5), reconnectMost)
	c.redials++
	dial := c.dialing
	return tui.Async(func() func() tea.Cmd {
		woke := waitAwake(c.kit.Env.Ctx, wait, time.Second)
		return func() tea.Cmd {
			// Skip reconnect if a newer watch stream already opened.
			if epoch != c.epoch || dial != c.dialing || c.kit.Env.Ctx.Err() != nil {
				return nil
			}
			if woke {
				c.redials = 0
			}
			return c.watch(reconnectWords)
		}
	})
}

// sleptBy is the minimum wall-clock jump over elapsed monotonic time that indicates system sleep.
const sleptBy = 2 * time.Second

// waitAwake sleeps off the UI thread for wait, returning true early if the host woke from sleep.
func waitAwake(ctx context.Context, wait, every time.Duration) bool {
	start := time.Now()
	wall := start.Round(0)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
		passed := time.Since(start)
		if time.Now().Round(0).Sub(wall)-passed > sleptBy {
			return true
		}
		if passed >= wait {
			return false
		}
	}
}

// shell returns allowed client environment variables and the local hostname for new sessions.
func (d *desk) shell(ctx context.Context, profile string) (map[string]string, string) {
	var extra []string
	// Resolve ${NAME} variable references.
	if value, err := app.Used(ctx, d.settings, terminalconfig.ClientEnvPassthrough, profile); err == nil {
		var held any
		yaml.Unmarshal([]byte(value), &held)
		extra = cast.ToStringSlice(held)
	}
	host, _ := os.Hostname()
	return tools.ClientVariables(extra), host
}
