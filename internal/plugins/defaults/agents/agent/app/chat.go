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
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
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
	// reconnect is the first wait before a dropped stream is asked for again. Each failed try doubles it up to reconnectMost.
	reconnect     = 3 * time.Second
	reconnectMost = time.Minute
	completions   = 50
)

// noProvider is the empty window's text while none of the profile's providers is ready.
const noProvider = "No provider is ready. Connect a provider in /providers."

// chat is a session window: the session's transcript, its docks and its composer.
type chat struct {
	desk     *desk
	kit      *tui.Kit
	composer *cards.Composer
	// callers marks, by ID, each approval and question set that the window already raised for the user. The marks survive the replay when a
	// stream opens again, so the window never raises the same wait twice
	callers map[string]bool
	// The goal row above the prompt as last drawn, nil while the session has no goal (goals.go)
	goalRows *goalLine
	// ownDetail is the detail level that /detail --session set for only this window. It is empty while the window follows the terminal
	// detail level (display.go)
	ownDetail string
	// timedText is the session time text that the status line showed last (display.go)
	timedText string
	// frontSeen is the front counter value from the last time this window came to the front among the terminal windows. The highest value
	// belongs to the most recent front window (voice.go)
	frontSeen int
	// lineage has every session that the window conversation went through while the window followed it, oldest first. The session on
	// screen comes last. docksOf has a []string copy of lineage for the dock reads that run off the UI loop
	lineage []string
	docksOf atomic.Value
	// folders caches the folders read off the UI loop to complete paths in the prompt. pathsFrom is the prompt text for a path completion
	// that waits on a folder read, and it is empty when no completion waits
	folders   cards.Folders
	pathsFrom string
	// slashed counts the slash line completion requests. A server request drops its answer when a later key changed the count
	// (complete.go)
	slashed  atomic.Int64
	markdown *render.Markdown
	// wheel, popupWheel and promptWheel track the recent mouse wheel steps over the transcript, the popup and the prompt, and set how far
	// the next scroll moves
	wheel       *wheel.Wheel
	popupWheel  *wheel.Wheel
	promptWheel *wheel.Wheel
	// runs has the lines that the user ran in the session after a mark such as !, and the running line comes last
	runs    []*lineRun
	sheet   *approval
	inquiry *inquiry
	// Answer to one of the agent's questions being typed in the prompt
	typing   *answering
	commands []*slashv1.Command
	// tools maps each server tool name to its tool, for each call's title, glyph and subject
	tools map[string]*toolsv1.Tool
	// read is the profile used when the window last read the commands, the tools and the splash
	read string
	// key identifies the window until its session exists
	key string
	// id is the session, and conversation is the first session in its compression chain, which the window keeps for its whole life
	id, conversation string
	// profile is the session profile. It is empty, meaning the terminal profile, until the session exists
	profile string
	title   string
	// Title asked for with /new or /clear before the session is made
	named string
	// number is the window number among this terminal's windows, and the window title is "Session N" until its session has a title or a
	// first message. first is the text from the first session message once the transcript has it, and the window keeps it for its whole
	// life. scanned is the count of transcript entries already searched for that message.
	number  int
	first   string
	scanned int
	// folder is the session working folder from its last state, and it is empty before the first state
	folder string
	// left is the session that the window before /clear showed. The first message includes it so the session hooks learn about the switch
	left string
	// tookUp is the time the window opened. The summary at quit measures the session time from it
	tookUp time.Time
	// When the last reply ended here, past which /copy copies that reply rather than what the mouse swept before it
	answered time.Time
	// Images the message being sent carries, set only while the prompt's line is taken (drop.go), and the line as typed with its long
	// pastes folded into chips, empty when it was typed as it goes
	images   []*sessionsv1.Media
	typedAs  string
	starting bool
	swapping bool
	entering bool
	replying bool
	// foreign marks a window opened on a session known to belong to another process or terminal so readOnly() is true immediately before
	// WatchResponse_State arrives and the composer never flashes editable.
	foreign       bool
	foreignOwner  *sessionsv1.Owner
	foreignHolder string
	foreignBy     string
	// replyTo is the approval request that words typed in the prompt deny, and outcome is the result for the last answered approval while
	// the reply runs
	replyTo string
	outcome string
	unseen  bool
	// agentsTold reports whether the window already showed the agents view key for this reply (working.go)
	agentsTold bool
	// stranded explains why the agent cannot answer in this window, from the single provider readiness test. It is empty while the agent can
	// answer
	stranded string
	// redials counts the tries to watch the session again since its stream last answered, and dialing counts the streams the window opened,
	// so a wait to reopen the stream does nothing when another stream opened in the meantime.
	redials, dialing int
	// asked counts the requests for each value that the window reads off the UI loop, so the window drops an answer that a later request
	// overtook: the marks for the empty prompt hint, the profile facts on screen, whether the agent can answer, and whether a new window
	// shows the splash
	asked struct{ hint, profile, ready, splash int }
	// Messages sent while the session is being made, each with its voice flags, sent in order once it is
	waiting []*agentv1.SendRequest
	epoch   int
	stop    context.CancelFunc
	// Prompt picked to rewind to, which the next line sent replaces, and when esc was last pressed on the empty idle prompt
	editing *rewinding
	// requeue identifies the waiting message that the prompt is changing. It is empty while the prompt has no waiting message to change
	requeue string
	primed  time.Time
	// quiet is set while an edit rewinds the session, so the prompt does not get the rewound text back
	quiet bool

	log   transcript
	folds map[string]bool
	// keptFiles has each file that keeps a tool's full output, read once a fold over it opened, by its path
	keptFiles map[string]*keptFile
	expanded  bool
	// pastesOpen reports whether pastes in the sent user messages show open. The paste key toggles it over a prompt with no chip
	// (pastes.go)
	pastesOpen bool
	thinking   string
	// rendered has the drawn markdown for each transcript text at the current width and look. markGen counts the full transcript drawings,
	// and each entry records the drawing that read it last, so a rewind releases the entries it removed
	rendered map[markdownOf]*markdownLines
	markGen  int
	// painted has the drawn transcript rows, and each part draws again only after its content changed
	painted painting
	// streaming and thought render the reply and its reasoning while they stream, and render each block once it can no longer change.
	// liveReply and liveThought keep what each stream drew last and how long that drawing took, so a costly stream draws less often, and the
	// final message takes its drawing from the stream once the message arrives. dueAt is when a stream drawn behind its text draws again,
	// and it is zero while no stream waits
	streaming, thought     render.Stream
	liveReply, liveThought pacing
	dueAt                  time.Time
	// spawned is the last drawn fan-out for the running reply, and hud is the status line readout for that fan-out
	spawned spawnDrawing
	hud     spawnReadout
	// toolsRead changes each time the window reads new tools, which draws the transcript again
	toolsRead int
	lines     []row
	rows      int
	shown     int
	top       int
	follow    bool
	prompt    int
	// bar is the scrollbar beside the transcript from the last drawing. barDrawn records the inputs for that drawing, and barX is the first
	// scrollbar column, or 0 when the transcript is too narrow for a scrollbar. grip keeps the thumb during a drag and lights the part under
	// the pointer
	bar      cards.Scrollbar
	barDrawn barDrawing
	barX     int
	grip     render.Grip
	// wide is the number of columns that the transcript and its rail took in the last drawing, short of the boxes beside it. bandAt is the
	// window row where the plugins' band under the transcript starts. aroundHeld is the region around the transcript with the ambient that
	// has a drag, and it is empty between drags.
	wide       int
	bandAt     int
	aroundHeld string
	// popAt is the window row that shows the completion popup's first visible row, popCut the number of popup rows cut off above it, and
	// popShown the number of popup rows shown, 0 while no popup shows.
	popAt, popCut, popShown int
	// selecting is true while the mouse button pressed on the prompt's text stays down, so the drag selects text in the prompt.
	selecting bool
	// docked has the dock content for the session. folded reports whether the docks fold to one line, working reports whether a reply runs
	// during the dock read, and poke is the nudge that reads the docks at once
	docked []dockedNow
	// panes has each dock's scrolling by the dock's key, and laid the panes laid in the last drawing, in their order from the top
	panes map[string]*dockPane
	laid  []*dockPane
	// Rows above the transcript that what plugins show there takes
	above   int
	folded  bool
	working atomic.Bool
	poke    chan struct{}
	// flanked has the plugin content beside the transcript from the last drawing, and did has the latest session events, which the window
	// reactions read
	flanked flanking
	did     doings
	// Subagents the session's turn runs and the spawn trees that finished, which /agents and /replay show, and whether the ticker that keeps
	// their running times current runs (ticking)
	spawn    spawnState
	counting bool
	// Spawn tree screen while it is open, repainted as events come
	tree *spawnScreen
	// limits has the session delegation state, its caps, its pause and the subagents that wait to resume, and the status line compares the
	// fan-out with it. The window reads it when its stream opens, when a fan-out starts, when a subagent ends or resumes, and when a reply
	// ends while subagents wait (subagents.go). limiting reports whether a read runs, and relimit asks for one more read once it answers.
	// listed is the state that waitRows, the waiting subagents as rows of the list of subagents, were made from, and relisted counts the
	// states they were made from
	limits   *agentv1.SubagentsResponse
	limiting bool
	relimit  bool
	listed   *agentv1.SubagentsResponse
	waitRows []*agentv1.Subagent
	relisted int
	// The user spoke the text being submitted, which goes on the voice mode route when it is sent as a message
	voiced bool
	// intro is the splash that a new window shows
	intro splash
	// limit is the question about the session account that hit its limit, shown in the window while that state lasts (logins.go), and
	// limitFor is the provider the last such question was about
	limit    *limitSheet
	limitFor string
	// failing is the card about the reply that failed last, with the fixes that fit its failure, while it shows
	failing *failureSheet
	// signIn is the offer to sign in again to the provider whose sign-in failed under the session's fallback, while it shows. signInFor is
	// the conversation whose message went back for a new sign-in before the window knew its provider, which opens that provider's accounts
	// once the session's state names it
	signIn    *signInSheet
	signInFor string
	// panel is the sheet with every session fact while that sheet is open, and factsSaid has the facts from the last build. accounts is the
	// account count for the session provider, and counted is the provider for that count (display.go)
	panel     *factsSheet
	factsSaid saidFacts
	accounts  int32
	counted   string
	// inside is where the window's facts sit, on its top edge or in its content, and their rows there (display.go)
	inside factsInside
	// board is the queued messages page while it is open, and it follows each change to the queue
	board *queueBoard
	// errands has the waits that the window started itself, oldest first. Each wait shows beside a turning spinner at the bottom of
	// the transcript and on the status line until it answers. errandN is the counter for errand IDs, and spun is the spinner frame from
	// the last drawing
	errands []errand
	errandN int
	spun    int
	// box has the events from the running session stream that the UI loop still has to take in
	box *inbox
	// toward is the folder that the window and its session are moving into while the check that it exists on this computer runs. It is
	// empty when no move is active
	toward string
	// hinted has the empty prompt hint about the liner marks, such as the shell that runs a line after !, read off the UI loop
	hinted []string
	// drawnBefore has the markdown drawn at the width and look from before the last change to either, and the window reuses it when that
	// width and look return
	drawnBefore markdownAt
}

// openingWords and reconnectWords are the transcript texts while the window waits for its session stream to answer: when it opens the
// session, and when it connects again after the stream dropped
const (
	openingWords   = "Opening the session..."
	reconnectWords = "Connecting again..."
)

// streamFrame is the minimum time between two deliveries of window stream events to the UI loop. A stream that sends a lot at once, such
// as a long session replay, a reply written a word at a time or a line that prints fast, reaches the loop once a frame regardless of its
// speed
const streamFrame = time.Second / 30

// errand is a wait that the window started itself, such as a save or a session read: the text that the window shows for it, and its start
// time
type errand struct {
	id    int
	text  string
	since time.Time
}

// await shows text beside a turning spinner at the bottom of the transcript and on the status line. The text stays until the returned
// function runs on the UI loop, when the window takes in the answer to that wait
func (c *chat) await(text string) func() {
	c.errandN++
	id := c.errandN
	c.errands = append(c.errands, errand{id: id, text: text, since: time.Now()})
	return func() {
		c.errands = slices.DeleteFunc(c.errands, func(e errand) bool { return e.id == id })
	}
}

// watched is a session stream event, and replay reports whether the event belongs to the session replay that opens every stream
type watched struct {
	response *agentv1.WatchResponse
	replay   bool
}

// openingQuiet is the pause that ends a stream's opening, and openingMost is the time after the opening's first event when the opening is
// passed on even while events keep coming, such as a running reply's words.
const (
	openingQuiet = 120 * time.Millisecond
	openingMost  = 2 * time.Second
)

// inbox gathers the events from one session stream that the UI loop still has to take in, and how the stream ended. It passes them to the
// loop at most once a frame. Only the loop ends the wait that the window shows until the stream answers
type inbox struct {
	mu     sync.Mutex
	events []watched
	queued bool
	ended  bool
	err    error
	// Ends the wait the window shows until the stream's first events come, nil once it ended
	reading func()
	// opening is true until the inbox passed on the stream's opening. The server sends the opening's events back to back, so the inbox keeps
	// them until the stream pauses for openingQuiet, or for openingMost after the first event, and passes them on as one batch. The window
	// then never shows a half-read session with its transcript, approvals or reply missing for a frame (I3). settle is the timer that delivers
	// the opening, and began is the first event's arrival.
	opening bool
	settle  *time.Timer
	began   time.Time
	// cut is true when the opening was passed on at openingMost while events still came, so part of the opening may follow it
	cut bool
}

// keep stores a stream event. The loop receives the stored events a frame after the first one, and the opening once it is
// complete.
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

// opened passes the stream's opening to the loop, once.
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

// whole reports whether the stream's opening was passed on complete: the stream paused or ended after it, rather than openingMost passing
// while its events still came.
func (b *inbox) whole() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.cut
}

// Keeps the end of the stream and the error it ended on, which the loop takes in after every event kept before it, at once when none waits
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

// take returns the events that wait for the loop, in arrival order, and reports whether the stream ended since the last take,
// with the error that ended it
func (b *inbox) take() ([]watched, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	events, ended, err := b.events, b.ended, b.err
	b.events, b.queued, b.ended = nil, false, false
	return events, ended, err
}

// answered ends the wait that the window shows until the stream answers, once, on the UI loop. It does nothing when there is no stream
func (b *inbox) answered() {
	if b != nil && b.reading != nil {
		b.reading()
		b.reading = nil
	}
}

func newChat(desk *desk, key string, session *sessionsv1.Session, profile string) *chat {
	kit := desk.kit
	c := &chat{
		desk: desk,
		kit:  kit,
		// The prompt resolves relative paths in the current window working folder, which changes when the window moves
		composer: cards.NewComposer(kit.Env.Theme, kit.Env.Keys, "", func() string { return kit.Env.WorkDir() }),
		markdown: render.NewMarkdown(),
		wheel:    wheel.New(),
		key:      key,
		id:       session.GetId(),
		// A session continues another session only when its store records a conversation ID
		conversation: cmp.Or(session.GetConversationId(), session.GetId()),
		profile:      cmp.Or(session.GetProfile(), profile),
		title:        session.GetTitle(),
		folds:        map[string]bool{},
		follow:       true,
		poke:         make(chan struct{}, 1),
		tookUp:       time.Now(),
	}
	if session.GetId() != "" {
		owner := session.GetOwner()
		live := desk.registry.of(session.GetId())
		switch {
		case owner != nil && owner.GetProcess() != "" && !owner.GetHere():
			c.foreign, c.foreignOwner, c.foreignHolder = true, owner, live.GetHolder()
			c.foreignBy = runBy(owner, c.foreignHolder, desk.host)
		case live != nil && !live.GetMine():
			c.foreign, c.foreignOwner, c.foreignHolder = true, owner, live.GetHolder()
			c.foreignBy = runBy(owner, c.foreignHolder, desk.host)
		}
	}
	// The prompt's history tells this window's lines apart by its key
	c.composer.SessionID = c.Key()
	c.composer.Literal = true
	c.composer.History = kit.History
	c.composer.Hint = c.hint()
	c.composer.OnStop = c.interrupt
	c.composer.Apply = c.take
	// Files dropped on the terminal or their paths pasted are attached: images for the model's eyes, other files and folders as references
	c.composer.Drops, c.composer.Mention = true, referenceTo
	// The prompt stores images pasted from the clipboard and PDF pages in the attachment folder that every window for this user shares, and a
	// PDF dropped on the terminal attaches its pages (pdf.go)
	c.composer.Pasted = agentconfig.Attached()
	c.composer.Pages = func(path, pages string) tea.Cmd { return c.pages(path, pages, "") }
	// The prompt reads its settings from the kit, such as whether the stashed message comes back after a send
	c.composer.Settings = kit.Env.Settings
	return c
}

// hint returns the empty prompt text: what typing does, and, once read, where a line after a liner mark runs, such as the shell after !
func (c *chat) hint() string {
	hint := "Message the agent · / for commands"
	for _, said := range c.hinted {
		hint += " · " + said
	}
	return hint
}

// readHint reads the liner mark hints for the empty prompt off the UI loop, because finding the shell for a line reads the disk. A prompt
// that still shows the old hint takes the new hint. Only this window shows the hint, so only this window draws again, and no window draws
// when the marks are unchanged or a later read overtook this read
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

// Title returns the window's name for its session (nameWith). It is never empty, so the window's top edge, its bar entry and the
// terminal's tab always show a name.
func (c *chat) Title() string { return c.nameWith("") }

// Titles returns the window's title forms, longest first: its full title, then a shorter whole-word form when the title runs past
// nameWidth, so a narrower frame keeps a title beside its status line instead of dropping the title altogether.
func (c *chat) Titles() []string {
	full := c.Title()
	if short := firstWords(full, nameWidth); short != "" && short != full {
		return []string{full, short}
	}
	return []string{full}
}

// nameWith returns what this terminal calls the window's session (sessionTitle): its title, the title asked for with /new, the title
// given (the server's title before the window hears it), its first message's first words, or the window's plain name "Session N". The
// window keeps each title as it was stored or typed, so each goes through safeLine before it is picked, and a title with nothing left after
// that gives way to the next.
func (c *chat) nameWith(title string) string {
	return sessionTitle(cmp.Or(safeLine(c.title), safeLine(c.named), safeLine(title)), c.opening(), c.number)
}

// opening returns the session's first message: the first user message that the transcript shows, in the form the user typed. Once found it
// stays for the window's lifetime, so a replay, a rewind or a compression never renames the window. Each entry is checked once, so a
// transcript without a user message costs nothing per frame.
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
		if m.GetRole() == sessionsv1.Role_ROLE_USER && !m.GetSummary() && !m.GetRemoved() && m.GetDisplay() != "hidden" {
			if text := cmp.Or(safeLine(m.GetShown()), safeLine(m.GetText())); text != "" {
				c.first = text
				break
			}
		}
	}
	return c.first
}

// live returns the window's session in the server's list format, built from the window's own state, for a session that the server's
// list leaves out (desk.mine): its marks, holder, family, title, start, profile, model and activity.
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

// failedLast reports whether the session's last reply failed by the window's stream, while no reply runs.
func (c *chat) failedLast() bool { return !c.log.busy && c.did.failed.After(c.did.began) }

// knownTime returns a timestamp's moment and whether the timestamp is set. The server sends an unset or zero timestamp when it does not
// know the moment.
func knownTime(stamp *timestamppb.Timestamp) (time.Time, bool) {
	if stamp == nil || stamp.GetSeconds() <= 0 || !stamp.IsValid() {
		return time.Time{}, false
	}
	return stamp.AsTime(), true
}

// on returns the session profile. It is empty, meaning the terminal profile, until the session exists
func (c *chat) on() string { return c.profile }

// Key returns the window key: its conversation once it has a session, so the window manager finds a window that already shows a session
func (c *chat) Key() string {
	if c.conversation != "" {
		return "session:" + c.conversation
	}
	return c.key
}

// typedHere reports whether a prompt line came from this window's prompt. The prompt stamps each line with the window's key when the line
// is entered, which is the window's first key until its session exists and the session's key after that.
func (c *chat) typedHere(session string) bool {
	return session == c.key || session == c.Key()
}

func (c *chat) Kind() string        { return "Session" }
func (c *chat) Session() string     { return c.id }
func (c *chat) Profile() string     { return c.on() }
func (c *chat) Glyph() string       { return c.kit.Env.Theme.Glyphs.Session }
func (c *chat) Selectable() bool    { return true }
func (c *chat) MinSize() (int, int) { return 40, 10 }

// SpaceLabel returns a short project or folder name for the workspace chip on the top bar. The project and the folder come with the
// session's state, so the name goes through safeLine.
func (c *chat) SpaceLabel() string {
	if proj := safeLine(c.log.state.GetProject()); proj != "" {
		return proj
	}
	dir := cmp.Or(c.log.state.GetDirectory(), c.folder)
	if dir == "" && c.kit != nil {
		dir = c.kit.Env.WorkDir()
	}
	base := filepath.Base(strings.TrimSpace(dir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return safeLine(base)
}

// readOnly reports whether this window cannot write its session, according to its state, or before the state arrives, according to its
// initial foreign ownership. Another process, terminal or the server then runs or owns the session.
func (c *chat) readOnly() bool {
	if c.log.state != nil {
		return !c.log.state.GetMine()
	}
	return c.foreign
}

// Hints returns nil, so the bottom bar has no buttons, because the top bar already shows ctrl+g.
func (c *chat) Hints() []wm.Hint {
	return nil
}

// chatState is the window state kept between runs: the session on screen, its conversation, its profile, and the process that saved it
type chatState struct {
	Session      string `json:"session,omitempty"`
	Profile      string `json:"profile,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Process      string `json:"process,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Start        int64  `json:"start,omitempty"`
	Host         string `json:"host,omitempty"`
}

// heldByAnotherLiveProcess reports whether a saved chat card belongs to another terminal process that is still running on this host.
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

// State returns the session on screen for the next run. It returns nil while the window has no session, and the next run then does not open
// a window for it
func (c *chat) State() any {
	if c.id == "" {
		return nil
	}
	return chatState{Session: c.id, Profile: c.on(), Conversation: c.conversation, Process: c.desk.processID, PID: os.Getpid(),
		Start: c.desk.processStart, Host: c.desk.host}
}

// Shows the session a saved state names from the window's start, before the window starts
func (c *chat) SetState(raw json.RawMessage) error {
	var st chatState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.Session != "" {
		c.id, c.profile, c.conversation = st.Session, cmp.Or(st.Profile, c.profile), cmp.Or(st.Conversation, st.Session)
	}
	return nil
}

// Notes that the window's key or what it keeps between runs changed: the layout is kept again, and the prompt's history follows the key
func (c *chat) rekeyed() {
	c.composer.SessionID = c.Key()
	c.kit.WM.LayoutChanged()
	c.desk.windows++
}

// SweepArea returns the window rows that the transcript fills. A mouse sweep past their edges scrolls the transcript
func (c *chat) SweepArea() (top, bottom int) { return c.above, c.above + c.shown }

// Scrolls the transcript under a sweep by rows, negative toward its start, the rows it moved
func (c *chat) SweepScroll(rows int) int {
	before := c.top
	c.scroll(rows)
	return c.top - before
}

// compactKeys are the window key map actions: compress the session now, like /compress, and write the message in the editor, like
// /prompt
var compactKeys = []keys.Action{
	{ID: "session.compact", Context: keys.Session, Label: "summarize", Doc: "Summarize older messages to make room, as /compress does"},
	{ID: "session.editor", Context: keys.Session, Label: "editor", Doc: "Edit the current draft in your editor, like /prompt"},
}

// CopySelection copies the prompt's selected text, which the interrupt key does before it stops a reply.
func (c *chat) CopySelection() (tea.Cmd, bool) {
	if c.readOnly() {
		return nil, false
	}
	return c.composer.CopySelection()
}

// SelectAll selects the whole prompt.
func (c *chat) SelectAll() {
	if !c.readOnly() {
		c.composer.SelectAll()
	}
}

// Answers reports whether the window handles an action. While another terminal or the server runs the session, the window handles only
// actions that do not write the session, and only then handles the clone
func (c *chat) Answers(action string) bool {
	if c.readOnly() {
		return slices.Contains(readOnlyActions, action) || strings.HasPrefix(action, "session.scroll.")
	}
	return action != "composer.attachments.clear" && action != "session.clone"
}

// readOnlyActions are the actions that a window handles while it cannot write its session
var readOnlyActions = []string{"session.clone", "session.facts", "session.expand", "session.collapse", "session.thinking", "agent.dock",
	agentsAction}

// Grabs reports whether a press on a cell grabs the cell rather than sweeping text, by the window's last drawing: a press on the completion
// popup, on the prompt's text, which places the cursor and selects text while dragged, on a fold, or on a scrollbar track, which moves the
// thumb with the drag. The scrollbars are the transcript's bar, each dock's bar, the bar beside the plugins' boxes, and the bars in those
// boxes.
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
		return c.bar.OnTrack(y)
	}
	return c.top+y < len(c.lines) && c.lines[c.top+y].fold != ""
}

// onBar reports whether the column x lies on the transcript's rail in the last drawing, which ends where the boxes beside the transcript
// start.
func (c *chat) onBar(x int) bool {
	return c.barX > 0 && x >= c.barX && x < c.barX+space.Rail
}

// onPopup reports whether a window row showed a completion popup row in the window's last drawing.
func (c *chat) onPopup(y int) bool {
	return c.popShown > 0 && y >= c.popAt && y < c.popAt+c.popShown
}

// Init registers the window with the desk, which tracks it after this point, and starts the reads for its content
func (c *chat) Init() tea.Cmd {
	c.desk.hold(c)
	if c.id == "" {
		return tea.Batch(c.reload(), c.check(), c.readHint(), c.preview())
	}
	return tea.Batch(c.reload(), c.watch(openingWords), c.readHint())
}

// reload reads the profile content for the window off the UI loop: the commands it lists, including its quick commands, the tools that its
// calls use, how reasoning shows, and whether a new window opens on the splash. The window reads it again after a move to another profile
// or a change to the profile commands. Only this window shows the result, so only this window draws again, and no window draws when the
// result changes nothing on screen: new commands while no command is being completed, tools that look the same, or the same reasoning
// display
func (c *chat) reload() tea.Cmd {
	on := c.on()
	c.read = on
	c.asked.profile++
	turn := c.asked.profile
	// folder is the session working folder, read on the UI loop. The list includes the project commands for that folder with the other
	// commands
	folder := cmp.Or(c.folder, c.kit.Env.WorkDir())
	load := tui.Reread(c, func() func() bool {
		ctx := c.kit.Env.Ctx
		// Skills turned off for this app do not offer a command here
		response, err := c.desk.slash.List(ctx, &slashv1.ListRequest{Profile: on, Surface: "tui", Folder: folder})
		listed, listErr := c.desk.tools.List(ctx, &toolsv1.ListRequest{Profile: on})
		var thinking string
		// app.Used reads the value the way the agent uses it, so a ${NAME} choice becomes the value from its variable
		if value, err := app.Used(ctx, c.desk.settings, agentconfig.Thinking, on); err == nil {
			yaml.Unmarshal([]byte(value), &thinking)
		}
		return func() bool {
			// The window moved to another profile meanwhile, or asked again, and that read is on its way
			if c.read != on || turn != c.asked.profile {
				return false
			}
			shows := false
			if err == nil {
				c.commands = response.GetCommands()
				// A command being typed gets the server commands as soon as they are read, not at the next key
				if c.renamed() {
					shows = true
				}
			}
			if listErr == nil {
				byName := map[string]*toolsv1.Tool{}
				for _, tool := range listed.GetTools() {
					byName[tool.GetName()] = tool
				}
				// The transcript draws its calls again only when a tool that its calls use looks different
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

// moved reads the profile content again when the window moved to a profile other than the last read profile
func (c *chat) moved() tea.Cmd {
	if c.on() == c.read {
		return nil
	}
	return c.reload()
}

// relocated moves the terminal with the session when the session state shows that the session left the terminal working folder for
// another folder. It does nothing on the first state, or while the terminal works in another folder. The terminal follows only the front
// window, so it follows a window behind the front window once that window comes to the front. It moves only into a folder on this computer,
// because a session on a server on another computer works in folders on that computer. A terminal that cannot enter the folder stays where
// it was and shows a note about the failure. The check that the folder exists on this computer runs off the UI loop, and a later session
// move replaces an earlier move with a check that has not answered
func (c *chat) relocated() tea.Cmd {
	folder, was := c.log.state.GetDirectory(), c.folder
	switch {
	case folder == "":
		return nil
	case was == "":
		c.folder = folder
		// The commands were listed for the window's folder, and the session's own project may bring others
		if filepath.Clean(folder) != filepath.Clean(c.kit.Env.WorkDir()) {
			return c.reload()
		}
		return nil
	case c.desk.front != nil && c.desk.front != c:
		return nil
	}
	c.folder = folder
	// The window is where it is on its way into, while a look runs
	here := cmp.Or(c.toward, c.kit.Env.WorkDir())
	if filepath.Clean(folder) == filepath.Clean(was) || filepath.Clean(here) != filepath.Clean(was) {
		return nil
	}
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
				c.log.note("This terminal could not move with its session into " + folder + ". " + strs.Full(err.Error()))
				return nil
			}
			// The breadcrumb for this terminal shows the current terminal working folder
			return c.desk.remember(c)
		}
	})
}

// check reads whether the agent can answer in this empty window: the provider for new sessions is ready, or any provider is ready when the
// profile has no provider setting, or the model is a shortcut to its own server. Only this window shows the answer, so only this window
// draws again, and no window draws when the answer is unchanged or a later check overtook this check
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
		// get reads each setting the way the agent uses it, with every ${NAME} replaced by the value from its variable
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
		// A model shortcut with its own server runs with no provider ready
		for name, shortcut := range shortcuts {
			if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(model)) && strings.TrimSpace(shortcut.BaseURL) != "" {
				why = ""
			}
		}
		return func() bool {
			// A check for a profile that the window has since left does not change the window
			if turn != c.asked.ready || c.on() != on || c.stranded == why {
				return false
			}
			c.stranded = why
			return true
		}
	})
}

// strandedWhy explains why the agent cannot answer with the providers for a profile, using the single readiness test: the provider for new
// sessions must be ready, or any provider when the profile has no provider setting. It is empty when the agent can answer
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
		// The provider words why it is not ready whole, naming itself
		return strs.Filled(entry.GetWhy(), entry.GetDisplayName()+" isn't ready, so the agent can't answer.")
	}
	return "The provider of new sessions is gone from this profile. Type /model to pick another model."
}

// sameLooks reports whether both maps have the same tools, each with the same title, glyph, subject and view, which are the only tool fields
// that a call drawing uses
func sameLooks(before, after map[string]*toolsv1.Tool) bool {
	if len(before) != len(after) {
		return false
	}
	for name, tool := range after {
		was, ok := before[name]
		if !ok || was.GetTitle() != tool.GetTitle() || was.GetIcon() != tool.GetIcon() || was.GetSubject() != tool.GetSubject() ||
			was.GetView() != tool.GetView() {
			return false
		}
	}
	return true
}

// What enter does with a message typed while the agent works, by the value of Enter while busy
var whileBusy = map[string]string{
	agentconfig.BusyQueue:     "enter sends it after this reply",
	agentconfig.BusySteer:     "enter adds it to this reply",
	agentconfig.BusyInterrupt: "enter interrupts the reply with it",
}

// Reasoning effort in words, the one list of their names every page reads
func effortTitle(effort string) string { return provider.EffortTitle(effort) }

// status returns the window activity text: waiting for the user, waiting on a task that the window started, working and what Enter does
// meanwhile, or what the prompt is doing, such as a history search. It is empty while the window is idle, and the status line then shows
// the session facts (display.go)
func (c *chat) status() string {
	switch {
	case len(c.log.approvals) > 0:
		return "waiting for your approval"
	case c.log.questions != nil:
		return "waiting for your answers"
	case len(c.errands) > 0:
		return c.errands[0].text
	case safeLine(c.log.activity) != "":
		// The activity can name a tool the model called, so it goes through safeLine
		return safeLine(c.log.activity)
	case c.log.busy && c.outcome != "":
		return "working · " + c.outcome
	case c.log.busy && !c.composer.Empty() && whileBusy[c.log.state.GetBusyInputMode()] != "":
		return "working · " + whileBusy[c.log.state.GetBusyInputMode()]
	case c.log.busy:
		return "working"
	}
	return c.composer.Status()
}

// How many times something happened, in words for once and twice
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return strconv.Itoa(n) + " times"
}

// Dollars with cents, or with four decimals below a cent
func money(dollars float64) string {
	if dollars < 0.01 {
		return fmt.Sprintf("$%.4f", dollars)
	}
	return fmt.Sprintf("$%.2f", dollars)
}

// contextDial returns how full the session context window is, in the form set by the Status facts setting: the share, then the size with a
// leading ~ when part of it is estimated and the window's label after the window, pinned or fallback, or only one of the two. It also
// returns the dial colour that alpha uses: warm from half full and bad from four fifths. The text is empty while the used size or the limit
// is unknown, or when the setting asks for neither part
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

// Number in a few characters: thousands as k and millions as M with a decimal when it says something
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
	// A window that may not write its session has no prompt
	if c.readOnly() {
		return []string{readOnlyContext, keys.Session}
	}
	// The stash panel takes its keys ahead of the prompt keys while the panel is open
	if c.composer.Stashing() {
		return []string{keys.Stash, keys.Session, keys.Text}
	}
	if c.composer.Completing() {
		return []string{keys.Complete, keys.Session, keys.Text}
	}
	// With vi keys on, the message box's mode takes its keys ahead of the session keys, so Esc leaves insert mode before it stops anything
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
		// The session stream, the dock reads and any line that the window runs end with the window. The session itself continues wherever it
		// runs
		if c.stop != nil {
			c.stop()
		}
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
		// While the facts sit on the bar, the focused window shows the facts that the bar leaves out, so both windows draw their facts again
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
		// An action that writes the session never reaches a window that may not write it, whatever sent it
		if c.readOnly() && !c.Answers(msg.ID) {
			return c, nil
		}
		return c, c.action(msg.ID)
	case tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg:
		// A window that may not write its session has no prompt to type into
		if c.readOnly() {
			return c, nil
		}
		before := c.composer.Value()
		cmd := c.composer.Update(msg)
		return c, tea.Batch(cmd, c.edited(before))
	case cards.ComposerMsg:
		// The composer takes a result that it read off the UI loop, such as a draft or an image to attach, when that result belongs to it
		return c, c.composer.Update(msg)
	case cards.FolderRead:
		// A completion that waited on a folder offers its paths now, unless the prompt changed meanwhile
		if waited := c.pathsFrom; waited != "" && waited == c.composer.Value() {
			return c, c.paths()
		}
		c.pathsFrom = ""
		return c, nil
	case tea.MouseWheelMsg:
		dir := wheelStep(msg.Button)
		fine := msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0
		now := time.Now()
		// A turn over the completion popup moves its highlight or scrolls the stash panel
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
		// A turn over the prompt scrolls its rows while it has more than it shows
		if dir != 0 && !c.readOnly() && msg.Y >= c.prompt {
			if c.promptWheel == nil {
				c.promptWheel = wheel.New()
			}
			if step := c.promptWheel.Step(dir, fine, now); c.composer.Wheel(msg.X, msg.Y-c.prompt, step) {
				return c, nil
			}
		}
		// A turn over what plugins show around the transcript goes to it
		if c.aroundMouse(msg) {
			return c, nil
		}
		// The window ignores horizontal wheel events instead of scrolling vertically
		if dir == 0 {
			return c, nil
		}
		// A turn over a dock or over the boxes beside the transcript scrolls them via the shared wheel curve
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
		// As far as Scroll speed and how fast the wheel turns say, a row a frame with a modifier held
		if step := c.wheel.Step(dir, fine, now); step != 0 {
			c.scroll(step)
		}
	case tea.MouseClickMsg:
		switch y := msg.Y - c.above; {
		case msg.Button != tea.MouseLeft:
		case c.onPopup(msg.Y):
			// A click on the popup picks the row under it, and never reaches the transcript the popup covers
			before := c.composer.Value()
			cmd, _ := c.composer.PopupClick(msg.X, msg.Y-c.popAt+c.popCut)
			if c.composer.Value() != before {
				return c, tea.Batch(cmd, c.complete(), c.mention())
			}
			return c, cmd
		case c.onFacts(msg.Y):
			// A click on the facts in the window opens every fact, like a click on the facts on the top edge
			return c, c.toggleFacts()
		case !c.readOnly() && msg.Y >= c.prompt:
			// The send button on the prompt's first row sends, or stops the reply while nothing is typed. A press on the prompt's text
			// places the cursor there and starts a selection that the drag extends
			if cmd, took := c.composer.Click(msg.X, msg.Y-c.prompt); took {
				return c, cmd
			}
			if c.composer.Holds(msg.X, msg.Y-c.prompt) {
				c.composer.Press(msg.X, msg.Y-c.prompt)
				c.selecting = true
			}
		case c.aroundMouse(msg):
		case c.dockAt(msg.X, msg.Y) != nil:
			// A press on a dock's rail scrolls the dock, and one on its head opens the page that lists all it shows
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
		// The prompt releases a grabbed thumb beside its rows or beside the popup, and ends a selection
		c.composer.Release()
		c.grip.Release()
		c.selecting = false
		c.flanked.scroll.Release()
		for _, p := range c.panes {
			p.scroll.Release()
		}
	case tui.ThemeMsg:
		// The window keys the transcript drawings by look, so the transcript draws again in the new look automatically
		c.composer.SetTheme(c.kit.Env.Theme)
	case keys.ChangedMsg:
		// The prompt edits with the keys the shortcuts and the vi keys switch give it now
		c.composer.Rebind()
	case cards.ShedMsg:
		// The window drops the markdown drawn for another width or look. When memory runs low, it drops every drawing and draws each text
		// again when that text shows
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
			// The window reads the splash again for its own profile, because the change may belong to another profile
			return c, c.readSplash()
		case agentconfig.QuickCommands:
			// The commands that the window lists and completes include the profile quick commands
			return c, c.reload()
		case providerconfig.Key:
			if c.id == "" || c.stranded != "" {
				return c, c.check()
			}
		}
	case cards.SubmitMsg:
		// A message for a session this window may not write, such as one spoken or sent from a list, is not sent, and the window says who
		// runs the session
		if c.typedHere(msg.Session) && c.readOnly() {
			c.log.note(c.runBy())
			return c, c.kit.WM.Touch(c)
		}
		if c.typedHere(msg.Session) {
			// The images of the line go with the message it sends, and with no later one
			c.images, c.typedAs = mediaOf(msg.Attachments), msg.Shown
			cmd := c.submit(msg.Text)
			c.images, c.typedAs = nil, ""
			return c, cmd
		}
	}
	return c, nil
}

// Opens what the fold shows when it was drawn folded and folds it when it was drawn open, drawing again the part it is in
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
		// The live spawn tree shows its subagents until it is folded, unless the part of the subagents starts folded (display.go)
		return c.fold(agentconfig.PartSubagents) != display.FoldFolded
	}
	return c.expanded
}

// Lets the folds that end in one of the suffixes go back to how they fold by default, drawing the transcript again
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
		// The key first stops this window's reply when it is being read aloud. After the reply is complete, stopping that speech is the
		// key's only effect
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
		// A prompt paste unfolds or folds back. With no chip in the prompt, the pastes in sent messages show or hide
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
		// An @ word being typed completes as a reference, any other word as a path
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
			return tea.Batch(cmd, c.complete())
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

// edited offers completions for the prompt after a key or an action changed its text from before: the commands for a slash line and the
// references for an @ word. A key that left the text as it was offers nothing new, and neither does a vi command that leaves the box in
// normal mode, where the user moves and edits rather than types, so a slash line never opens the popup under a vi motion or edit. The
// completion key still opens it there
func (c *chat) edited(before string) tea.Cmd {
	if c.composer.Value() == before || c.composer.ViContext() == keys.ViNormal {
		return nil
	}
	return tea.Batch(c.complete(), c.mention())
}

func (c *chat) take(text string, replace int) tea.Cmd {
	typed := []rune(c.composer.Value())
	set := c.composer.SetValue(string(typed[:min(replace, len(typed))]) + text)
	if command, ok := c.command(text); c.entering && replace == 0 && ok && !needsArgument(command.GetUsage()) {
		return tea.Batch(set, c.composer.Send())
	}
	return set
}

// needsArgument reports whether a command cannot run without typed text after it: its usage has an argument in angle brackets outside
// every optional part, so "[enable|disable <tool>...]" needs no argument and "<message>" requires an argument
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

// paths offers the paths that start with the last prompt word, from folders read off the UI loop. For a folder that is still being read,
// the offers arrive after the read, unless the prompt changed meanwhile
func (c *chat) paths() tea.Cmd {
	value := c.composer.Value()
	start := strings.LastIndexAny(value, " \t\n") + 1
	offers, ready, read := c.folders.Offers(c, value[start:], c.kit.Env.WorkDir(), cards.PathFile, completions)
	if c.pathsFrom = ""; !ready {
		c.pathsFrom = value
		// A loading row shows where the folder paths will appear, and the keys still reach the prompt
		c.composer.Offer(value, []cards.Offer{{Display: cards.Loading}}, utf8.RuneCountInString(value[:start]))
		return read
	}
	c.composer.Offer(value, offers, utf8.RuneCountInString(value[:start]))
	return read
}

func (c *chat) scroll(rows int) {
	c.scrollTo(c.top + rows)
}

// scrollTo shows the transcript from row top, and follows the transcript end when top is the last possible first row
func (c *chat) scrollTo(top int) {
	last := max(len(c.lines)-c.shown, 0)
	c.top = min(max(top, 0), last)
	c.follow = c.top == last
}

// pressBar pages for a press on a scrollbar cap and grabs the thumb for a press on the track. A press beside the thumb moves the thumb
// under the pointer.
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

// Hover lights the scrollbar part under the pointer on the transcript's bar, a dock's bar, the bar beside the plugins' boxes, a bar in
// those boxes, the prompt's bar or the popup's bar. It reports whether a lit part changed, which is the only case in which the window is
// drawn again.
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

// View lays the window out from the top: the band that plugins show above the transcript, then the transcript beside its scrollbar's rail,
// then the docks, then the composer, each block space.Gap rows apart from the next. The bands and the docks end at the transcript's last
// text column, short of the rail. The completion popup is painted over the rows above the composer, a gap above it.
func (c *chat) View(w, h int) string {
	// A window that may not write its session has no prompt and no gap above it
	readOnly := c.readOnly()
	c.composer.Fit(w)
	c.composer.SetBusy(c.log.busy)
	prompt, gap := min(c.composer.Height(), max(h-leastRows, 1)), space.Gap
	if readOnly {
		prompt, gap = 0, 0
	}
	line := lineWidth(w)
	top, bottom := c.around(line)
	// The plugins keep their band rows as drawn, so the window lays its own rows after them in a fresh slice
	top, bottom = slices.Clip(top), slices.Clip(bottom)
	if len(top) > 0 {
		top = append(top, make([]string, space.Gap)...)
	}
	docks := c.dock(w, h)
	dock := stacked(bottom, docks)
	docksEnd := len(dock)
	// The facts that do not fit on the top edge are the last block above the prompt, on the rows they keep at this width
	factsAt := -1
	facts := c.factsBlock(w)
	if len(facts) > 0 {
		if len(dock) > 0 {
			dock = append(dock, make([]string, space.Gap)...)
		}
		factsAt = len(dock)
		dock = append(dock, facts...)
	}
	// The docks are a block apart from the transcript above them
	if len(dock) > 0 {
		dock = append(make([]string, space.Gap), dock...)
	}
	c.rows = max(h-prompt-gap-len(dock)-len(top), 1)
	c.above = len(top)
	c.prompt = c.above + c.rows + len(dock) + gap
	c.placeDocks(c.above + c.rows + space.Gap + docksEnd - len(docks))
	c.inside.at, c.inside.shown = -1, 0
	if factsAt >= 0 {
		c.inside.at, c.inside.shown = c.above+c.rows+space.Gap+factsAt, len(facts)
	}
	c.bandAt = c.above + c.rows + space.Gap
	// Plugin content beside the transcript takes a gutter at its right or a band under it, and the transcript keeps the rest
	c.flank(w, c.rows)
	wide, tall := w-c.flanked.gutter, c.rows-c.flanked.band
	c.wide = wide
	// The visible sheet covers the bottom of the transcript, and the transcript keeps its last rows visible above the sheet
	c.shown = max(tall-c.kit.WM.SheetRows(c, w, h), 1)
	c.intro.drawn = false
	// The transcript keeps its last columns for its scrollbar's rail where it is wide enough for one. A new window's splash takes the whole
	// width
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
		// A transcript without a rail has no thumb to hold or light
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

// wheelStep returns the rows that a wheel button scrolls: -1 up, 1 down, and 0 when the wheel turns sideways.
func wheelStep(button tea.MouseButton) int {
	switch button {
	case tea.MouseWheelUp:
		return -1
	case tea.MouseWheelDown:
		return 1
	}
	return 0
}

// leastRows is the number of rows the composer leaves at least for the rest of a window.
const leastRows = 3

// lineWidth returns the columns from the mark column to the last text column in a pane w columns wide: the pane less the scrollbar's rail
// in a pane wide enough for a scrollbar, and the full pane in a narrower pane, the same way the transcript lays itself out.
func lineWidth(w int) int {
	if w >= cards.ScrollbarWidth {
		return w - space.Rail
	}
	return w
}

// railed returns a scrollbar pane's row: its text in the inner columns up to the last text column, the rail's blank columns, then the bar's
// cell. The blank is written on its own, so no text ever reaches the bar.
func railed(row string, inner int, cell string) string {
	return render.Fit(row, inner) + strings.Repeat(" ", space.Rail-render.BarWidth) + cell
}

// stacked joins blocks of rows, each space.Gap rows apart from the next, leaving out an empty block.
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

// gutter returns the scrollbar column beside the visible transcript rows, with its turns ticked along the track. It draws again only after
// the transcript position, the transcript length, its turns, the look or the paging keys changed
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

// barAt keys the scrollbar's last drawn column: its size, the transcript's length, the first visible row, the layout that gave the turn
// ticks, the look, the paging chords and the part lit under the pointer.
type barAt struct {
	height, total, offset, laid int
	look                        theme.ID
	up, down                    string
	lit                         render.ScrollPart
}

// barDrawing is the scrollbar column from the last drawing and the inputs for that drawing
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
	// The app reports a command that it runs itself to the session pre_command hooks, the same way the server reports its own commands
	id, on := c.id, c.on()
	if cmd, ok := c.local(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	if cmd, ok := c.kit.Slash(text); ok {
		c.observe(id, on, text)
		return cmd
	}
	// A stop phrase typed alone while voice input is on turns it off instead of going to the model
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

// Sends a line to the session: a command, or a message on the voice mode route when the user spoke it. Every message tells the model
// when the user cut a spoken reply off before it
func (c *chat) send(text string) tea.Cmd {
	// Writing to a session here makes this app its owner after this point, regardless of the surface that had it before
	request := &agentv1.SendRequest{Text: text, Voice: c.voiced, Surface: "tui", Media: c.images, Shown: c.typedAs}
	if _, command := c.command(text); !command {
		c.wrote(text)
		request.Interrupted = c.desk.voice.cut()
		// The server answers a slash word that this window does not know, and its answer also lists the nearest window commands
		if strings.HasPrefix(text, "/") {
			for _, known := range c.catalog() {
				request.Known = append(request.Known, known.GetName())
				request.Known = append(request.Known, known.GetAliases()...)
			}
		}
	}
	return c.post(request)
}

func (c *chat) post(request *agentv1.SendRequest) tea.Cmd {
	if c.starting {
		c.waiting = append(c.waiting, request)
		return nil
	}
	text := request.GetText()
	// A window that may not write its session sends nothing, such as words voice heard
	if c.readOnly() {
		c.log.note(c.runBy())
		return nil
	}
	// A new session starts in the window working folder, read here on the UI loop because the UI loop moves the window
	id, epoch, named, profile, left, on, dir := c.id, c.epoch, c.named, c.profile, c.left, c.on(), c.kit.Env.WorkDir()
	c.starting = id == ""
	creating := c.starting
	// The transcript says the line goes until the server took it, and that the session is being made for the first one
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
		if err == nil {
			request.SessionId, request.Profile = id, on
			if !c.desk.told(id) {
				request.Launch = c.desk.asked.Launch()
			}
			_, err = c.desk.agents.Send(ctx, request)
		}
		if err == nil {
			// The session hooks get the session end once the app exits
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
				if c.named != "" {
					c.title, c.named = c.named, ""
				}
				c.desk.migrateFamily(c.key, cmp.Or(conversation, id))
				c.rekeyed()
				c.desk.restatus()
				// The session was made through the store, which may have something to tell, such as a database it set aside as it opened
				cmds = append(cmds, c.watch(openingWords), c.desk.hear())
			}
			if err == nil && request.Left != "" {
				c.left = ""
			}
			c.starting = false
			switch {
			case err != nil && refusedFor(err, agentconfig.NeedsModel):
				// A session with no model opens the Model step automatically and shows nothing else. The message waits in the box until
				// the user picks a model
				if c.composer.Empty() {
					cmds = append(cmds, c.composer.SetValue(text))
				}
				cmds = append(cmds, configapp.Alone(c.kit, c.desk.settings, on, agentconfig.Model))
			case err != nil && refusedFor(err, agentconfig.ProviderNotConfigured):
				// A session whose provider is not set up or connected opens the providers page, and the message waits in the box
				cmds = append(cmds, c.sentBack(unsent(err), text), c.providersAt(""))
			case err != nil && refusedFor(err, agentconfig.ProviderSignIn):
				// A session whose provider needs a new sign-in opens that provider's accounts, and the message waits in the box
				cmds = append(cmds, c.sentBack(unsent(err), text), c.signInAgain(creating))
			case err != nil && (refusedFor(err, agentconfig.ProviderCredentialsExhausted) || refusedFor(err, agentconfig.ProviderRateLimited)):
				// A provider out of credit, or waiting out a rate limit until the time the refusal names, leaves the message in the box
				cmds = append(cmds, c.sentBack(unsent(err), text))
			case err != nil:
				said := unsent(err)
				if refused, ok := refusal(err); ok {
					said = refused
				}
				cmds = append(cmds, c.sentBack(said, text))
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

// refusal returns the single line that the server sends for a refused write when another terminal or the server runs the session. Any other
// error returns false
func refusal(err error) (string, bool) {
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		return "", false
	}
	return lang.Reason(err), true
}

// refusedFor reports whether the server sent a message back with the error detail that says why, such as NeedsModel for a session with no
// model
func refusedFor(err error, why string) bool {
	var refused *connect.Error
	if !errors.As(err, &refused) {
		return false
	}
	return slices.ContainsFunc(refused.Details(), func(detail *connect.ErrorDetail) bool { return detail.Type == why })
}

// unsent returns the note for a message the server sent back: that it was not sent, and the server's reason
func unsent(err error) string {
	return "**Your message was not sent.** " + strs.Sentence(lang.Reason(err))
}

// sentBack notes in the transcript why a message went back unsent, and puts the message back in the message box when the box is empty
func (c *chat) sentBack(said, text string) tea.Cmd {
	if !c.composer.Empty() {
		c.log.note(said)
		return nil
	}
	c.log.note(said + " It is back in the message box.")
	return c.composer.SetValue(text)
}

// providersAt opens the providers page on the profile the window's menus use: at the accounts of the provider named, where the user signs
// in to it, or at the list of providers for none
func (c *chat) providersAt(name string) tea.Cmd {
	at := ""
	if name != "" {
		at = providerapp.LoginsOf + name
	}
	return c.kit.Open(providerapp.Screen, profile.Join(c.menuProfile(), at))
}

// signInAgain opens the accounts of the session's provider after a message went back for a new sign-in. A window that has no state for
// the session yet, as for the first message of a new session, opens them once the session's state names its provider
func (c *chat) signInAgain(creating bool) tea.Cmd {
	if creating || c.log.state == nil {
		c.signInFor = c.conversation
		return nil
	}
	return c.providersAt(c.log.state.GetProvider())
}

// signInSheet is the offer to sign in again to the provider whose sign-in failed, with the look and the keys of the question about an
// exhausted account. provider is that provider, by its name in the profile
type signInSheet struct {
	limitSheet
	provider string
}

func (q *signInSheet) Title() string { return "Sign in again" }
func (q *signInSheet) Key() string   { return q.chat.key + ":signin" }

// Update puts the offer away on its close key, and takes every other key and click as the exhausted-account question does
func (q *signInSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if action, ok := msg.(wm.ActionMsg); ok && action.ID == "palette.close" {
		return q, q.chat.dropSignIn()
	}
	return q, q.update(msg)
}

// offerSignIn offers in the window to sign in again to the provider the event names: the session moved to its fallback because that
// provider's sign-in failed, and the fallback failed the reply too. A newer offer replaces the one before
func (c *chat) offerSignIn(event *agentv1.SignIn) tea.Cmd {
	at := strings.TrimSpace(event.GetProvider())
	if c.readOnly() || at == "" {
		return nil
	}
	title := cmp.Or(strs.Line(event.GetProviderTitle()), at)
	intro := title + " needs you to sign in again."
	if why := strs.Line(event.GetWhy()); why != "" {
		intro += " Its sign-in failed: " + strs.Sentence(why)
	}
	if fallback := strs.Line(event.GetFallback()); fallback != "" {
		intro += " The session moved to " + fallback + ", which failed this reply too."
	}
	q := &signInSheet{limitSheet: limitSheet{chat: c, intro: intro}, provider: at}
	q.acts = []loginAction{{"Sign in to " + title, "Open the accounts of " + title + " and sign in again", "sign in", func() tea.Cmd {
		return tea.Batch(c.dropSignIn(), c.providersAt(at))
	}}}
	before := c.dropSignIn()
	c.signIn = q
	return tea.Batch(before, c.kit.WM.Attach(c, q))
}

// dropSignIn removes the offer to sign in again from the window
func (c *chat) dropSignIn() tea.Cmd {
	if c.signIn == nil {
		return nil
	}
	sheet := c.signIn
	c.signIn = nil
	return c.kit.WM.DismissCard(sheet)
}

// failureSheet is the card in the window after a reply failed: why it failed, in the words its failure carries, and the fixes that fit
// that failure, with the look and the keys of the question about an exhausted account. provider is the provider the failure names, by its
// name in the profile
type failureSheet struct {
	limitSheet
	provider string
}

func (q *failureSheet) Title() string { return "Reply failed" }
func (q *failureSheet) Key() string   { return q.chat.key + ":failure" }

// Update puts the card away on its close key, and takes every other key and click as the exhausted-account question does
func (q *failureSheet) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if action, ok := msg.(wm.ActionMsg); ok && action.ID == "palette.close" {
		return q, q.chat.dropFailure()
	}
	return q, q.update(msg)
}

// The ways a refused credential is fixed, as Failure.auth names them: signing in again, or a new key
const (
	fixSignIn = string(provider.AuthOAuth)
	fixKey    = string(provider.AuthAPIKey)
)

// showFailure shows in the window why the reply failed and the fixes that fit the failure: send the message again or once the provider
// takes requests again, sign in again or change the key, add credit or an account, check the address of the user's own server, summarize
// the session or start a new one, choose another reasoning effort or another model, or check icebath itself. Every field of the failure
// that a person acts on shows: the provider and the model, why, whether sending again can work, the way the credential is fixed and the
// variable its key is read from, when the provider takes requests again, and the failure's own words in place of the window's. A newer card
// replaces the one before. The offer to sign in again already covers a refused sign-in of the provider it names, and the question about an
// exhausted account covers a limit or credit of the provider it names, so neither gets a card of its own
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
	title := cmp.Or(strs.Line(event.GetProviderTitle()), at)
	who := cmp.Or(title, "The provider")
	model := strs.Line(event.GetModel())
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
	gloss := agentfailure.Gloss(code, "the session", "the session's")
	switch said := strs.Line(event.GetMessage()); {
	case said != "":
		intro += " " + strs.Full(said)
	case labeled:
		intro += " " + label
	case gloss != "":
		intro = strings.TrimSuffix(intro, ".") + " because " + gloss + "."
	default:
		intro += " " + layerWords(layer, title)
	}
	reset, resets := knownTime(event.GetResets())
	resets = resets && reset.After(now)
	if resets {
		intro += " " + who + " takes requests again at " + clockAt(reset, now) + "."
	}
	if env := strs.Line(event.GetKeyEnv()); env != "" && event.GetAuth() == fixKey {
		intro += " The key is read from " + env + "."
	}
	if !event.GetRetryable() {
		intro += " Sending it again fails the same way until this is fixed."
	}
	q := &failureSheet{limitSheet: limitSheet{chat: c, intro: intro}, provider: at}
	// A fix that opens a page or runs a command puts the card away. Waiting for the provider keeps it open until the server answers, with
	// the reason in it when the server refused
	act := func(label, does, verb string, run func() tea.Cmd) {
		q.acts = append(q.acts, loginAction{label, does, verb, func() tea.Cmd { return tea.Batch(c.dropFailure(), run()) }})
	}
	line := func(text string) func() tea.Cmd { return func() tea.Cmd { return c.commandLine(text) } }
	accounts := func() tea.Cmd { return c.providersAt(at) }
	// A provider that named when it takes requests again is waited for first, since sending at once meets the same limit
	if resets && limited && at != "" && event.GetRetryable() {
		when := clockAt(reset, now)
		id, on := c.id, c.on()
		q.acts = append(q.acts, loginAction{"Send it again at " + when, "Retry your last message once " + who + " takes requests again", "wait",
			func() tea.Cmd {
				return tui.Async(func() func() tea.Cmd {
					response, err := c.desk.agents.WaitAccount(kit.Env.Ctx, &agentv1.WaitAccountRequest{SessionId: id, Provider: at, Profile: on})
					return func() tea.Cmd {
						switch {
						case err != nil:
							q.running, q.note = false, lang.Reason(err)
							return nil
						case response.GetState() != "armed":
							q.running, q.note = false, who+" no longer says when it takes requests again. Send your message again now, or pick another model."
							return nil
						}
						c.log.note("Retrying last message at " + clockAt(response.GetRetryAt().AsTime(), time.Now()) + ".")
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
			act("Sign in to "+title+" again", "Open the accounts of "+title+" and sign in", "sign in", accounts)
		default:
			act("Change the key for "+title, "Open the accounts of "+title+" and set a key that works", "change key", accounts)
		}
	case agentfailure.LayerBilling:
		if at != "" {
			act("Add credit or an account", "Open the accounts of "+title+" to add credit or another account", "accounts", accounts)
		}
	case agentfailure.LayerEndpoint:
		if at != "" {
			act("Check "+title, "Open "+title+" to check the address of its server", "check", accounts)
		}
	case agentfailure.LayerDisk, agentfailure.LayerGateway:
		act("Check icebath", "Run /doctor to check storage and the server", "check", line("/doctor"))
	}
	switch provider.Reason(code) {
	case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge:
		act("Summarize the session", "Summarize older messages to make room, as /compress does", "summarize", line("/compress"))
		act("Start a new session", "Open a new window with a new session and keep this one", "new", line("/new"))
	case provider.ReasonReasoningConfig:
		act("Choose the reasoning effort", "Pick an effort the provider offers for this model", "effort", line("/reasoning"))
	}
	if code == codeInvalidProvider && at != "" {
		act("Open the providers", "See the providers this profile has", "providers", func() tea.Cmd { return c.providersAt("") })
	}
	// A failure of icebath's own is fixed by no other model
	if layer != agentfailure.LayerDisk && layer != agentfailure.LayerGateway {
		act("Pick another model", "Choose this session's model", "model", line("/model"))
	}
	before := c.dropFailure()
	c.failing = q
	return tea.Batch(before, kit.WM.Attach(c, q))
}

// codeInvalidProvider is the code of a failure on a provider the profile no longer has
const codeInvalidProvider = "invalid_provider"

// layerWords returns why a reply failed in the window's own words, for a failure that carries no words and no reason with words of its own:
// what failed on the way to the model by the layer it failed at, with the provider's title where it is known
func layerWords(layer, title string) string {
	switch layer {
	case agentfailure.LayerDisk:
		return "The disk that holds your sessions is full. Free some space on it."
	case agentfailure.LayerStreaming:
		return "The connection dropped while the reply came in."
	case agentfailure.LayerEndpoint:
		if title == "" {
			return "The server at the address you set could not be reached."
		}
		return "The server at the address set for " + title + " could not be reached."
	case agentfailure.LayerAuth:
		return cmp.Or(title, "The provider") + " did not accept the account."
	case agentfailure.LayerBilling:
		if title == "" {
			return "The account has no credit or usage left."
		}
		return "The account at " + title + " has no credit or usage left."
	case agentfailure.LayerGateway:
		return "icebath itself failed while running the reply."
	}
	return cmp.Or(title, "The provider") + " did not answer."
}

// dropFailure removes the card about the failed reply from the window
func (c *chat) dropFailure() tea.Cmd {
	if c.failing == nil {
		return nil
	}
	sheet := c.failing
	c.failing = nil
	return c.kit.WM.DismissCard(sheet)
}

// commandLine runs a command as if it were typed in the prompt: one the window runs itself, one a screen answers, or one it sends the
// server, each told to the session's pre_command hooks as a typed one is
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

// clockAt returns a moment on this computer's clock: the time alone for today, with the weekday within the coming week, and with the date
// further off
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

// failed returns the text for a write that did not go through: only the refusal line, otherwise what failed and why
func failed(what string, err error) string {
	if refused, ok := refusal(err); ok {
		return refused
	}
	return "**" + what + "** " + strs.Sentence(lang.Reason(err))
}

// runBy returns who runs or created the session for a window that cannot write it
func (c *chat) runBy() string {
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
	stopping := c.await("Stopping the reply...")
	return tui.Async(func() func() tea.Cmd {
		_, err := c.desk.agents.Stop(c.kit.Env.Ctx, &agentv1.StopRequest{SessionId: id, Profile: on})
		return func() tea.Cmd {
			stopping()
			if err != nil {
				c.log.note(failed("The reply did not stop.", err))
			}
			return nil
		}
	})
}

// clone copies the session into a new session that this terminal runs, with the given title. A window for the new session replaces this
// window, with text in its prompt. The copy has the full session, or with before set, the messages before that message. The cloned session
// continues wherever it runs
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
				c.log.note("**The session was not cloned.** " + strs.Sentence(lang.Reason(err)))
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

// watch follows the session, and the transcript shows the reading text beside a spinner until the stream first answers. The window gathers
// the stream events off the UI loop and takes them in at most once a frame, in arrival order, so a long session replay or a reply written a
// word at a time costs one delivery per frame rather than one per event
func (c *chat) watch(reading string) tea.Cmd {
	if c.stop != nil {
		c.stop()
	}
	ctx, stop := context.WithCancel(c.kit.Env.Ctx)
	c.stop = stop
	c.dialing++
	id, epoch, on := c.id, c.epoch, c.on()
	c.followed(id)
	go c.docking(ctx, on, epoch)
	c.box.answered()
	box := &inbox{reading: c.await(reading), opening: true}
	c.box = box
	// Only this window draws again for the stream events, however many windows are open
	send := func() { c.kit.ApplyTo(c, func() tea.Cmd { return c.intake(epoch, box) }) }
	return tea.Batch(c.desk.remember(c), func() tea.Msg {
		stream, err := c.desk.agents.Watch(ctx, &agentv1.WatchRequest{SessionId: id, Profile: on})
		if err == nil {
			defer stream.Close()
		}
		first := true
		for err == nil {
			var response *agentv1.WatchResponse
			if response, err = stream.Receive(); err == nil {
				box.keep(watched{response: response, replay: first}, send)
				first = false
			}
		}
		// A stream the window stopped ends without a word. One that ended on its own is taken in after every event that came before its end
		if ctx.Err() == nil {
			box.end(err, send)
		}
		return nil
	})
}

// intake takes in the stream's events since the last frame, in their order, then the stream's end once it ended. The first events end the
// wait that the window shows until the stream answers. The stream's opening arrives as one batch (inbox.keep), and then the window updates
// what the opening leaves out (opened).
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
	opening := len(events) > 0 && events[0].replay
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
	// An idle session's event may come with a new process, so its docks are read again.
	if len(events) > 0 && !c.log.busy {
		c.nudge()
	}
	if ended {
		cmds = append(cmds, c.dropped(epoch, err))
		inward = false
	}
	// An event that changes the session state that other cards also show, such as its activity, its title or its subagents, draws every
	// card again
	if !inward {
		c.kit.WM.Repaint()
	}
	return tea.Batch(cmds...)
}

// within reports whether a stream event changes only this window's content: the reply words while they stream, the current tool activity,
// or a message or notice added to the transcript. Any other event may change the session state that other cards show
func within(response *agentv1.WatchResponse) bool {
	switch response.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta, *agentv1.WatchResponse_Progress, *agentv1.WatchResponse_Activity, *agentv1.WatchResponse_Message,
		*agentv1.WatchResponse_Notice:
		return true
	}
	return false
}

// opened updates the window after its stream's opening, for what the opening leaves out. A reply that ran when the stream last answered
// and that a complete opening (whole) does not report has ended in the meantime, so the window takes in the reply's end just like a live
// event. The session's activity besides its reply comes from the server's list. A wait that the window has not called the user for calls
// now. The subagents are brought up to date with the server (reconcile).
func (c *chat) opened(epoch int, heardBusy, whole bool) tea.Cmd {
	var cmds []tea.Cmd
	// An opening cut short may report the reply after the batch, so the server list decides in that case: a session that the server does
	// not list, or lists as idle, has no running reply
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

// received takes in a single event from the session's stream. replay marks a stream's first event, which restarts the transcript, and
// opening marks every event in the stream's opening, which reports the session's current state rather than new activity. Opening
// events never ring a bell, read text aloud, count the reply's tokens or start a reply in the window.
func (c *chat) received(epoch int, response *agentv1.WatchResponse, replay, opening bool) tea.Cmd {
	if epoch != c.epoch {
		return nil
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
	c.noted(response, replay || opening, busy)
	var cmds []tea.Cmd
	if state := response.GetState(); state != nil {
		// The window follows its session to the profile the server says it runs on, such as after /profile moved it, and keeps its
		// conversation
		if on := state.GetProfile(); on != "" {
			c.profile = on
		}
		if conversation := state.GetConversationId(); conversation != "" && conversation != c.conversation {
			c.conversation = conversation
			c.rekeyed()
		}
		// A message that went back for a new sign-in before the window knew the session's provider opens that provider's accounts now
		if due := c.signInFor; due != "" {
			c.signInFor = ""
			if due == c.conversation {
				cmds = append(cmds, c.providersAt(state.GetProvider()))
			}
		}
		// The stash goes to the session file only while this window can write the session
		cmds = append(cmds, c.stashIn(), c.fastClosing(), c.countAccounts(state.GetProvider()))
		if c.desk.front == c && c.desk.display.at == display.StatusTop {
			c.desk.restatus()
		}
	}
	if !replay && !opening {
		// Voice reads aloud the reply to a message sent from this window while the reply streams, by its own rule
		c.desk.voice.reply(c, response, busy, c.log.busy)
	}
	// The waiting messages page lists the messages in their current state and order
	if response.GetQueue() != nil && c.board != nil && c.board.id == c.id {
		c.board.follow(c.log.queued)
	}
	if title := response.GetTitle(); title != "" && title != c.title {
		c.title = title
	}
	// The conversation continued in a new session after context compression, and the window stays on the same conversation
	if next := response.GetContinued(); next != "" && next != c.id {
		c.id = next
		c.followed(next)
		c.rekeyed()
		cmds = append(cmds, c.desk.remember(c))
	}
	if c.quiet && response.GetRewind() != nil {
		c.quiet, taken = false, ""
	}
	// worked rings the bells, counts the reply tokens and shows the agents view hint (working.go), and tipLongTool and tipBusy show the
	// long tool tip and the busy tip (tips.go)
	cmds = append(cmds, c.worked(response, replay || opening, busy, waited), c.tipLongTool(response, replay || opening),
		c.tipBusy(response, replay || opening))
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
	// The question about an exhausted account offers more fixes than the card about the failure the account caused, so it takes that card's
	// place. A failure the offer to sign in again or that question already covers gets no card of its own (showFailure)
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
	// The message taken back is stored text, so the box shows it the way safe draws it, and what goes back to the model is what the user sees
	if taken != "" && c.composer.Empty() {
		cmds = append(cmds, c.composer.SetValue(safe(taken)))
	}
	// A reply that starts makes the card about the reply that failed before it stale
	if !busy && c.log.busy {
		c.spawn.closing = false
		cmds = append(cmds, c.dropFailure())
	}
	if busy != c.log.busy {
		c.working.Store(c.log.busy)
		c.nudge()
		c.desk.restatus()
	}
	if busy && !c.log.busy {
		c.unseen, c.answered = c.kit.Focused() != wm.Card(c), time.Now()
		// The window lists the commands again, because the turn may have started an extension in the session project that adds commands
		cmds = append(cmds, c.desk.remember(c), c.reload())
		// The window keeps the subagents from the finished turn for /replay, also on disk, once every subagent has finished
		if tree := c.spawn.finish(c.id); tree != nil {
			cmds = append(cmds, c.saveTree(tree))
			c.tree.refresh()
		}
		// A subagent that waited to resume may have given up or resumed with this reply, which its result woke
		if len(c.limits.GetWaiting()) > 0 {
			cmds = append(cmds, c.delegationLimits())
		}
		// The reply may have changed the context files the session's prompt looks for, which the open facts panel lists
		if c.panel != nil {
			cmds = append(cmds, c.panel.readFiles())
		}
	}
	// The bar follows the window name and whether the window waits on the user, and the terminal title and status follow the front session's
	// activity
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
	// A window that can no longer write its session drops the request it was answering and releases the prompt
	if mine != !c.readOnly() {
		if c.readOnly() {
			c.desk.forget(c.id, c.conversation)
		}
		c.desk.restatus()
		if c.readOnly() {
			c.unedit()
			c.typing, c.replying, c.replyTo, c.requeue = nil, false, "", ""
			c.composer.Hint = c.hint()
		}
	}
	return tea.Batch(append(cmds, kept, c.ask(), c.inquire(), c.moved(), c.relocated())...)
}

// dropped takes in the end of the session's stream and asks for the stream again after a wait. The window keeps every detail it showed
// while it connects again, and a running reply still shows as running. The next stream's opening reports the session's current state
// (opened), so after a dropped stream, a server restart or a sleeping computer the same details show again without any user action (I3).
func (c *chat) dropped(epoch int, err error) tea.Cmd {
	if epoch != c.epoch {
		return nil
	}
	// The session is missing: a window for a new session replaces this window and shows a note. A window that never saw its session on
	// this connection, such as a window reopened on another server, reports that the session is not on this server rather than deleted
	if connect.CodeOf(err) == connect.CodeNotFound {
		next := c.desk.start(nil, c.on())
		if c.log.state == nil {
			next.log.note("This window's session is not on this server.")
		} else {
			next.log.note("This window's session was deleted.")
		}
		return c.kit.WM.Replace(c, next)
	}
	// The transcript says the window connects again from the moment the stream dropped until the next one answers, or the window leaves the
	// session
	if c.box != nil {
		c.box.answered()
		c.box.reading = c.await(reconnectWords)
	}
	// The window asks a server that stays away less and less often, from the first wait up to the longest. A computer that wakes from
	// sleep asks again at once and restarts from the first wait
	wait := min(reconnect<<min(c.redials, 5), reconnectMost)
	c.redials++
	dial := c.dialing
	return tui.Async(func() func() tea.Cmd {
		woke := waitAwake(c.kit.Env.Ctx, wait, time.Second)
		return func() tea.Cmd {
			// A window that connected again meanwhile, such as on a wake, has its stream already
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

// sleptBy is how far the wall clock may run ahead of the time that passed while awake before the wait counts the computer as asleep.
const sleptBy = 2 * time.Second

// waitAwake waits off the UI loop for the duration, or until the context ends, and returns early and true once the computer woke from
// sleep in the meantime: the wall clock then ran ahead of the time that passed while the computer was awake. So a window or a list that
// connects again after a sleep does so one check after the wake rather than at the end of a long wait. It checks every interval.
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

// shell returns the shell variables that a new session for the profile takes as its client variables, and the name of this machine: the
// behaviour variables, the toolchain, and the names in the profile client variables setting
func (d *desk) shell(ctx context.Context, profile string) (map[string]string, string) {
	var extra []string
	// app.Used reads the setting the way the agent uses it, with every ${NAME} replaced by the names from its variable
	if value, err := app.Used(ctx, d.settings, terminalconfig.ClientEnvPassthrough, profile); err == nil {
		var held any
		yaml.Unmarshal([]byte(value), &held)
		extra = cast.ToStringSlice(held)
	}
	host, _ := os.Hostname()
	return tools.ClientVariables(extra), host
}
