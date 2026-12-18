package app

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechapp "github.com/nickheyer/icebath/v2/internal/speech/app"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1/referencesv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen IDs for the sessions list and the waiting-session jump.
const (
	sessionsScreen = "sessions"
	waitingScreen  = "waiting"
)

// readOnlyContext is the keymap context for a session owned by another terminal or the server.
const readOnlyContext = "session.readonly"

// sessionKeys defines keymap actions for the session window.
var sessionKeys = []keys.Action{
	{ID: "session.model", Context: keys.Session, Label: "model", Doc: "Choose this session's model"},
	{ID: "session.clone", Context: readOnlyContext, Label: "clone", Doc: "Clone this session into a new session in this terminal",
		Default: []string{"enter"}},
}

type desk struct {
	// Cached sections and settings from the last settings listing.
	pagesRead pagesListings
	kit       *tui.Kit
	sessions  sessionsv1connect.SessionServiceClient
	agents    agentv1connect.AgentServiceClient
	slash     slashv1connect.SlashServiceClient
	providers providerv1connect.ProviderServiceClient
	settings  configv1connect.ConfigServiceClient
	tools     toolsv1connect.ToolServiceClient
	views     *toolsapp.Registry
	// references completes @ mentions in the prompt.
	references referencesv1connect.ReferencesServiceClient
	// docks are plugin views anchored above the prompt.
	docks []toolsapp.Dock
	// liners execute prefixed lines such as ! shell commands.
	liners []toolsapp.Liner
	// around renders plugin views around the focused transcript.
	around *toolsapp.Surround
	front  *chat
	// Cached setting values read by tool views and a change counter to trigger redraws.
	shown     map[string]string
	shownRead int
	// Open chat windows, sequential numbering for unnamed sessions, window count, and status bar revision.
	chats    []*chat
	opened   int
	numbers  map[string]int
	windows  int
	restated uint64
	// Session registry and tracking maps: unread finished sessions, locally owned sessions, detached live states, top-bar hidden
	// sessions, sessions closing or deleting, pending idle releases, and stable family color slots.
	registry   *registry
	fresh      map[string]bool
	owned      map[string]bool
	kept       map[string]*agentv1.LiveSession
	hidden     map[string]bool
	ending     map[string]bool
	releasing  map[string]context.CancelFunc
	familyID   map[string]int
	nextFamily int
	// Process identity used to avoid reopening cards owned by another active terminal.
	processID    string
	processStart int64
	// Startup state flags: whether the initial window opened and whether to resume the latest session.
	booted, resumeLast bool
	// Whether this terminal saves a session breadcrumb for relaunch continuation.
	crumbs bool
	// Launch flags and a set tracking sessions that have already received them.
	asked    *agentlaunch.Asked
	mu       sync.Mutex
	launched map[string]bool
	// Speech engines and voice input controller.
	speech *speech.Speech
	voice  *voicing
	// Whether turn summaries are disabled.
	unsummed bool
	// Directory for per-session stashed drafts (empty stores drafts in memory).
	stashes string
	// Transcript and status bar display configuration.
	display displaying
	// Notification and progress indicator configuration.
	works works
	// Initial and active profile names, plus closed sessions messaged from this terminal for the quit summary.
	home, here string
	visited    visits
	// Tips already shown or started in each profile during this run.
	tipped map[shownTip]bool
	// Local hostname used to distinguish local vs remote session owners.
	host string
}

func Register(registry *app.Registry, views *toolsapp.Registry, asked *agentlaunch.Asked, sp *speech.Speech) {
	views.Register(delegateView{})
	registry.Register(&desk{views: views, asked: asked, launched: map[string]bool{}, speech: sp,
		display: displaying{fields: agentconfig.FieldNames(), folds: display.FoldDetail}})
}

func (d *desk) Screens(conn *connect.Client) []tui.Screen {
	d.kit, d.front, d.chats = nil, nil, nil
	d.opened, d.windows, d.restated, d.nextFamily = 0, 0, 0, 0
	d.booted = false
	d.home, d.here, d.visited = "", "", nil
	d.tipped = nil
	d.pagesRead.mu.Lock()
	d.pagesRead.known = nil
	d.pagesRead.mu.Unlock()
	d.display.ticks, d.display.clocking, d.display.polls = 0, 0, 0
	d.display.powered = false
	d.sessions = sessionsv1connect.NewSessionServiceClient(conn)
	d.agents = agentv1connect.NewAgentServiceClient(conn)
	d.slash = slashv1connect.NewSlashServiceClient(conn)
	d.providers = providerv1connect.NewProviderServiceClient(conn)
	d.settings = configv1connect.NewConfigServiceClient(conn)
	d.tools = toolsv1connect.NewToolServiceClient(conn)
	d.references = referencesv1connect.NewReferencesServiceClient(conn)
	d.docks = d.views.Docks(conn)
	d.liners = d.views.Lines(conn)
	d.around = toolsapp.NewSurround(d.views.Ambients(conn))
	d.shown = map[string]string{}
	d.registry = newRegistry(d)
	d.fresh, d.numbers, d.owned = map[string]bool{}, map[string]int{}, map[string]bool{}
	d.kept, d.hidden, d.ending = map[string]*agentv1.LiveSession{}, map[string]bool{}, map[string]bool{}
	d.releasing = map[string]context.CancelFunc{}
	d.familyID = map[string]int{}
	d.processID = strconv.Itoa(os.Getpid()) + "-" + strs.Random(6)
	d.processStart, _ = proc.StartTime(os.Getpid())
	d.host = hostName()
	d.stashes = stashFolder()
	d.voice = d.voicing(conn, d.speech)
	follows := map[string]func(*tui.Kit, string) tea.Cmd{sessionsconfig.TerminalContinue: d.follow, sessionsconfig.ResumeLast: d.followResume,
		speechconfig.Input:      func(kit *tui.Kit, value string) tea.Cmd { return d.at(kit).voice.follow(value) },
		agentconfig.TurnSummary: d.followSummary, profileconfig.Active: d.started}
	// Re-check provider readiness when a provider or default model setting changes.
	refreshStranded := func(kit *tui.Kit, _ string) tea.Cmd {
		desk := d.at(kit)
		var cmds []tea.Cmd
		for _, c := range desk.chats {
			if c.id == "" || c.stranded != "" {
				cmds = append(cmds, c.check())
			}
		}
		return tea.Batch(cmds...)
	}
	for _, key := range []string{agentconfig.Provider, agentconfig.Model, agentconfig.Aliases} {
		follows[key] = refreshStranded
	}
	// Refresh voice input when speech settings change.
	for _, key := range []string{speechconfig.SpeakReplies, speechconfig.SubmitMode, speechconfig.BargeIn, speechconfig.BargeInGrace,
		speechconfig.BargeInMultiplier, speechconfig.Beep, speechconfig.BeepVolume, speechconfig.Debug, speechconfig.MaxRecording,
		speechconfig.SilenceDuration, speechconfig.SilenceThreshold, speechconfig.StopPhrases, speechconfig.ThinkingSound, speechconfig.TTSProvider,
		speechconfig.StreamingMinLen, speechconfig.STTEnabled, speechconfig.STTProvider, speechconfig.Streaming, speechconfig.WakeEnabled,
		speechconfig.WakeSurface, speechconfig.WakeInput, speechconfig.WakeProvider, speechconfig.WakePhrase, speechconfig.WakeSensitivity,
		speechconfig.WakeConfirmationFrames, speechconfig.WakeNewSession, speechconfig.WakeProfileRouting} {
		follows[key] = func(kit *tui.Kit, _ string) tea.Cmd { return d.at(kit).voice.refresh() }
	}
	for _, key := range d.views.Settings() {
		follows[key] = func(_ *tui.Kit, value string) tea.Cmd {
			if was, ok := d.shown[key]; !ok || was != value {
				d.shown[key], d.shownRead = value, d.shownRead+1
			}
			return nil
		}
	}
	// Subscribe to display and notification settings.
	maps.Copy(follows, d.displayFollows())
	maps.Copy(follows, d.worksFollows())
	chatPlaces := map[string]string{approvalContext: "approvals", questionContext: "agent's questions", rewindContext: "rewind list",
		spawnContext: "subagents", readOnlyContext: "a session run by another terminal", limitContext: "account limit", factsContext: "session facts"}
	chatKeys := slices.Concat(approvalKeys, questionKeys, rewindKeys, dockKeys, compactKeys, pasteKeys, spawnKeys, voiceKeys, sessionKeys, leading())
	return append([]tui.Screen{
		{
			ID:      "chat",
			Group:   tui.GroupSessions,
			Order:   10,
			Title:   "New session",
			Short:   "Start a session with any profile",
			Actions: chatKeys,
			Where:   chatPlaces,
			Startup: true,
			Suggest: true,
			Follows: follows,
			// Register the session desk and start registry, notification, and wake watchers.
			Start: func(kit *tui.Kit) tea.Cmd {
				d.at(kit)
				kit.SetSessionDesk(deskSessions{d})
				return tea.Batch(d.registry.follow(), d.hear(), d.watchWakes())
			},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				d.at(kit)
				name, _ := profile.Split(argument)
				// On startup, open the resumed session, keep restored windows, open the latest session if configured, or open a new draft.
				if !d.booted {
					d.booted = true
					if id := sessions.Resumed(kit.Env.Ctx); id != "" {
						return d.openSession("", id)
					}
					if len(d.chats) > 0 && argument == "" {
						return nil
					}
					if d.resumeLast && argument == "" {
						return d.openNewest()
					}
				}
				return kit.WM.OpenHere(d.start(nil, name))
			},
			// Reopen a window from saved state, skipping cards owned by another live terminal process.
			Reopen: func(kit *tui.Kit, key string, state json.RawMessage) wm.Card {
				var st chatState
				if json.Unmarshal(state, &st) != nil || st.Session == "" {
					return nil
				}
				if d.heldByAnotherLiveProcess(st) {
					return nil
				}
				d.at(kit)
				return d.start(&sessionsv1.Session{
					Id:             st.Session,
					Profile:        st.Profile,
					ConversationId: st.Conversation,
					Directory:      st.Directory,
					Title:          st.Title,
					Preview:        st.Preview,
					Source:         st.Source,
				}, "")
			},
		},
		// Voice configuration screen.
		speechapp.Screen(conn, d.speech, d.voice.mode),
		// Voice slash commands (/voice, /wake) and hidden tab-page aliases (/recognition, /speech).
		{
			ID:    "voice.command",
			Short: "Talk to the agent and hear its replies",
			Slash: []string{"voice"},
			Usage: "[on|off|tts]",
			Open:  func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).voice.command(kit, argument) },
		},
		{
			ID:    "wake.command",
			Short: "Say a phrase to start talking, hands-free",
			Slash: []string{"wake"},
			Usage: "[on|off]",
			Open:  func(kit *tui.Kit, argument string) tea.Cmd { return d.at(kit).voice.wake(kit, argument) },
		},
		{
			ID:      "voice.recognition",
			Aliases: []string{"recognition"},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				return d.at(kit).voice.pageOf(argument, speechapp.AtRecognition)
			},
		},
		{
			ID:      "voice.speech",
			Aliases: []string{"speech"},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				return d.at(kit).voice.pageOf(argument, speechapp.AtSpeech)
			},
		},
		{
			ID:      sessionsScreen,
			Group:   tui.GroupSessions,
			Order:   20,
			Title:   "Sessions",
			Short:   "Find a session and open, rename, archive, or delete it",
			Slash:   []string{"sessions", "switch", "session"},
			Usage:   "[@profile] [active | search terms]",
			Actions: sessionsKeys,
			Where:   map[string]string{sessionsContext: "sessions"},
			Suggest: true,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				d.at(kit)
				from, _ := kit.Focused().(*chat)
				named, argument := profile.Split(argument)
				// When given a single long token (>=16 chars), open that session ID directly.
				if words := strings.Fields(argument); len(words) == 1 && len(words[0]) >= 16 {
					return d.openSession(named, words[0])
				}
				return (&browser{desk: d, from: from, profile: named}).open(argument)
			},
		},
		{
			ID:    waitingScreen,
			Group: tui.GroupSessions,
			Order: 22,
			Title: "Go to the waiting session",
			Short: "Open the session waiting for your input",
			Ready: func(*tui.Kit) bool { return d.registry != nil && d.registry.waiting() != nil },
			Open: func(kit *tui.Kit, _ string) tea.Cmd {
				d.at(kit)
				if s := d.registry.waiting(); s != nil {
					return d.openSession(s.GetProfile(), s.GetSessionId())
				}
				return nil
			},
		},
		d.goalList(),
		d.agentArea(),
		d.helperArea(),
		d.subagentArea(),
	}, d.switches()...)
}

func (d *desk) at(kit *tui.Kit) *desk {
	if kit != nil && kit.WM != nil && d.kit != kit {
		d.kit = kit
		kit.Report(d.report)
	}
	return d
}

// restatus marks the status bar and cached session rows dirty.
func (d *desk) restatus() {
	d.restated++
	if d.kit != nil {
		d.kit.Restatus()
	}
}

// start creates a chat window for session or a new draft on named, preserving any existing bar number.
func (d *desk) start(session *sessionsv1.Session, named string) *chat {
	d.opened++
	c := newChat(d, "new:"+strconv.Itoa(d.opened), session, named)
	c.number = d.opened
	if n, ok := d.numbers[session.GetId()]; ok {
		c.number = n
	}
	d.adopt(c)
	return c
}

// hold registers c in the open chat list and refreshes the status bar.
func (d *desk) hold(c *chat) {
	d.cancelRelease(c.id, c.conversation)
	if !slices.Contains(d.chats, c) {
		d.chats = append(d.chats, c)
		d.windows++
		d.restatus()
		if d.kit != nil && d.kit.Env != nil && d.kit.Env.Send != nil {
			d.kit.ApplyBehind(d.registry.notify)
		}
	}
}

// cancelRelease aborts any pending background idle-release RPC for ids when a session is reopened or deleted.
func (d *desk) cancelRelease(ids ...string) {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if cancel, ok := d.releasing[id]; ok {
			cancel()
			delete(d.releasing, id)
		}
	}
}

// closed removes c from the open chat list and releases its resources.
func (d *desk) closed(c *chat) tea.Cmd {
	d.chats = slices.DeleteFunc(d.chats, func(open *chat) bool { return open == c })
	d.windows++
	var release tea.Cmd
	if c.id != "" {
		if c.swapping && !c.readOnly() && c.log.state.GetRelation() != relationSubagent {
			d.owned[c.id] = true
			if c.conversation != "" {
				d.owned[c.conversation] = true
			}
			if live := d.registry.of(c.id); live != nil {
				d.kept[c.id] = live
			} else {
				// Keep an idle fallback until the next Ongoing update arrives so stale flags do not persist.
				snap := c.live()
				snap.Busy, snap.Waiting = false, false
				d.kept[c.id] = snap
			}
		} else {
			ids := append([]string{c.id, c.conversation}, c.lineage...)
			d.forget(ids...)
			if !c.readOnly() && !d.ending[c.id] && (c.conversation == "" || !d.ending[c.conversation]) &&
				c.log.state.GetRelation() != relationSubagent &&
				d.showing(c.id) == nil && (c.conversation == "" || d.showing(c.conversation) == nil) &&
				!c.log.busy && len(c.log.approvals) == 0 && c.log.questions == nil {
				release = d.releaseIdle(c.id, c.conversation, c.on(), c.watchDone)
			}
		}
	}
	if d.front == c {
		d.front = nil
		d.terminal()
	}
	d.restatus()
	// Record the visit for the quit summary if the user sent a message in this window.
	d.remembered(c)
	// Release voice input resources without persisting setting changes and notify session watchers.
	return tea.Batch(d.voice.closed(c), d.registry.notify(), release)
}

// releaseIdle tells the server to release an idle session after its chat window closes so it leaves the top bar and store ownership.
func (d *desk) releaseIdle(id, conv, on string, watchDone <-chan struct{}) tea.Cmd {
	if id == "" || d.agents == nil || d.kit == nil || d.kit.Env == nil || d.kit.Env.Ctx == nil {
		return nil
	}
	d.cancelRelease(id, conv)
	if d.ending == nil {
		d.ending = map[string]bool{}
	}
	d.ending[id] = true
	if conv != "" {
		d.ending[conv] = true
	}
	if d.releasing == nil {
		d.releasing = map[string]context.CancelFunc{}
	}
	rctx, cancel := context.WithCancel(d.kit.Env.Ctx)
	d.releasing[id] = cancel
	if conv != "" && conv != id {
		d.releasing[conv] = cancel
	}
	agents := d.agents
	return tui.Async(func() func() tea.Cmd {
		if watchDone != nil {
			wait := time.NewTimer(500 * time.Millisecond)
			select {
			case <-watchDone:
			case <-rctx.Done():
			case <-wait.C:
			}
			wait.Stop()
		}
		var err error
		for _, delay := range []time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond} {
			if delay > 0 {
				pause := time.NewTimer(delay)
				select {
				case <-pause.C:
				case <-rctx.Done():
					pause.Stop()
					return nil
				}
			}
			if rctx.Err() != nil {
				return nil
			}
			_, err = agents.Shut(rctx, &agentv1.ShutRequest{SessionId: id, Profile: on, Idle: true})
			if err == nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
				break
			}
		}
		return func() tea.Cmd {
			cancel()
			if rctx.Err() != nil {
				return nil
			}
			delete(d.releasing, id)
			if conv != "" {
				delete(d.releasing, conv)
			}
			if err == nil {
				if d.registry == nil || d.registry.of(id) == nil {
					delete(d.ending, id)
					if conv != "" {
						delete(d.ending, conv)
					}
				}
				d.restatus()
				if d.registry != nil {
					return d.registry.notify()
				}
				return nil
			}
			delete(d.ending, id)
			if conv != "" {
				delete(d.ending, conv)
			}
			d.restatus()
			return nil
		}
	})
}

// closeDeleted closes or replaces open chat windows whose session was deleted, returning any replacement for replacedFrom.
func (d *desk) closeDeleted(deleted map[string]bool, replacedFrom *chat) (tea.Cmd, *chat) {
	var victims []*chat
	for _, c := range d.chats {
		if deleted[c.id] || (c.conversation != "" && deleted[c.conversation]) {
			victims = append(victims, c)
		}
	}
	if len(victims) == 0 {
		return nil, replacedFrom
	}
	var cmds []tea.Cmd
	nextFrom := replacedFrom
	remaining := len(d.chats)
	for _, c := range victims {
		c.swapping = false
		if d.ending == nil {
			d.ending = map[string]bool{}
		}
		if c.id != "" {
			d.ending[c.id] = true
		}
		if c.conversation != "" {
			d.ending[c.conversation] = true
		}
		if remaining <= 1 {
			next := d.start(nil, c.on())
			if nextFrom == c {
				nextFrom = next
			}
			cmds = append(cmds, d.kit.WM.Replace(c, next))
		} else {
			remaining--
			if nextFrom == c {
				nextFrom = nil
			}
			cmds = append(cmds, d.kit.WM.Close(c))
		}
	}
	return tea.Batch(cmds...), nextFrom
}

// Close releases open session streams, liner runs, audio devices, and wake-word resources on exit.
func (d *desk) Close() error {
	for id, cancel := range d.releasing {
		cancel()
		delete(d.releasing, id)
	}
	if d.registry != nil {
		d.registry.close()
	}
	for _, c := range d.chats {
		if c.stop != nil {
			c.stop()
			c.stop = nil
		}
		c.stopLine()
		c.box.close()
	}
	if d.voice != nil {
		d.voice.close()
	}
	d.chats, d.front, d.kit = nil, nil, nil
	return nil
}

// showing returns the open chat window displaying id, or nil if none.
func (d *desk) showing(id string) *chat {
	if id == "" {
		return nil
	}
	for _, c := range d.chats {
		if c.id == id || c.conversation == id || c.Key() == id {
			return c
		}
	}
	return nil
}

// openSession resolves id (following continuations to the tip) and focuses or opens its window.
func (d *desk) openSession(name, id string) tea.Cmd {
	if c := d.showing(id); c != nil {
		return d.kit.WM.Focus(c)
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true, Profile: name})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("Could not open session. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return d.show(response.GetSession())
		}
	})
}

// openSessionBeside resolves id and opens it in a tiled window beside existing ones.
func (d *desk) openSessionBeside(name, id string) tea.Cmd {
	if c := d.showing(id); c != nil {
		return d.kit.WM.Focus(c)
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true, Profile: name})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("Could not open session. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return d.openBeside(response.GetSession())
		}
	})
}

// show focuses an open window for the session, opens subagents beside their parent, reuses empty draft windows, or opens a new window.
func (d *desk) show(session *sessionsv1.Session) tea.Cmd {
	if session != nil {
		d.cancelRelease(session.GetId(), session.GetConversationId())
		delete(d.ending, session.GetId())
		delete(d.ending, session.GetConversationId())
		if d.unhide(session.GetId(), session.GetConversationId()) {
			d.restatus()
		}
	}
	if c := d.showing(session.GetId()); c != nil {
		return d.kit.WM.Focus(c)
	}
	if c := d.showing(session.GetConversationId()); c != nil {
		return d.kit.WM.Focus(c)
	}
	if session.GetRelation() == relationSubagent {
		return d.openBeside(session)
	}
	if from, ok := d.kit.Focused().(*chat); ok && d.kit.WM.Has(from.Key()) && from.id == "" && strings.TrimSpace(from.composer.Value()) == "" {
		return d.swap(from, session, "")
	}
	return d.kit.WM.OpenOrFocus(d.start(session, ""))
}

// openBeside opens the session in its own window beside existing windows, or focuses the window already showing it.
func (d *desk) openBeside(session *sessionsv1.Session) tea.Cmd {
	if session != nil {
		d.cancelRelease(session.GetId(), session.GetConversationId())
		delete(d.ending, session.GetId())
		delete(d.ending, session.GetConversationId())
		if d.unhide(session.GetId(), session.GetConversationId()) {
			d.restatus()
		}
	}
	return d.kit.WM.OpenOrFocus(d.start(session, ""))
}

// cloneSession branches session into a new locally owned session and opens it.
func (d *desk) cloneSession(name, id string) tea.Cmd {
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Branch(ctx, &sessionsv1.BranchRequest{Id: id, Profile: name, Source: "tui"})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("Could not clone session. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			if cloned := response.GetSession(); cloned != nil && cloned.GetId() != "" {
				d.owned[cloned.GetId()] = true
			}
			return d.show(response.GetSession())
		}
	})
}

// kanbanRunBy and kanbanRunner describe automated Kanban worker sessions, which are read-only in interactive terminals.
const (
	kanbanRunBy  = "Managed by a Kanban board task. Clone it to continue interactively."
	kanbanRunner = "managed by kanban"
)

// runByOf returns a description of the remote owner if id is read-only to this terminal.
func (d *desk) runByOf(id string, owner *sessionsv1.Owner) string {
	said, _ := d.sessionRunBy(id, "", owner)
	return said
}

// sessionRunBy returns a description of the owner or automation controller if id is read-only to this terminal,
// and reports whether that text already advises the user to clone the session.
func (d *desk) sessionRunBy(id, source string, owner *sessionsv1.Owner) (string, bool) {
	if source == sessions.SourceKanban {
		return kanbanRunBy, true
	}
	live := d.registry.of(id)
	switch {
	case owner.GetProcess() != "" && !owner.GetHere():
		return runBy(owner, live.GetHolder(), d.host), false
	case live != nil && !live.GetMine() && !live.GetShared():
		return runBy(owner, live.GetHolder(), d.host), false
	}
	if c := d.showing(id); c != nil && c.readOnly() {
		return c.runBy(), c.kanban
	}
	return "", false
}

// runnerOf returns a short owner label for list columns if id is read-only, or "" if writable.
func (d *desk) runnerOf(id string, owner *sessionsv1.Owner) string {
	return d.sessionRunner(id, "", owner)
}

// sessionRunner returns a short owner or automation label for list columns if id is read-only, or "" if writable.
func (d *desk) sessionRunner(id, source string, owner *sessionsv1.Owner) string {
	if source == sessions.SourceKanban {
		return kanbanRunner
	}
	live := d.registry.of(id)
	switch {
	case owner.GetProcess() != "" && !owner.GetHere():
		return runner(owner, "")
	case live != nil && !live.GetMine() && !live.GetShared():
		return runner(owner, live.GetHolder())
	}
	if c := d.showing(id); c != nil && c.readOnly() {
		if c.kanban {
			return kanbanRunner
		}
		if c.log.state == nil && c.foreign {
			return runner(c.foreignOwner, c.foreignHolder)
		}
		return runner(c.log.state.GetOwner(), c.log.state.GetHolder())
	}
	return ""
}

// heldElsewhere reports whether another terminal currently holds id as its active session.
func (d *desk) heldElsewhere(id string) bool {
	live := d.registry.of(id)
	return live != nil && !live.GetMine() && live.GetHolder() != ""
}

// deskSessions implements the kit's session desk interface.
type deskSessions struct{ d *desk }

func (s deskSessions) Open(profile, id string) tea.Cmd  { return s.d.openSession(profile, id) }
func (s deskSessions) Clone(profile, id string) tea.Cmd { return s.d.cloneSession(profile, id) }

func (s deskSessions) RunBy(id string, owner *tui.Owner) string {
	return s.d.runByOf(id, stored(owner))
}

func (s deskSessions) Runner(id string, owner *tui.Owner) string {
	return s.d.runnerOf(id, stored(owner))
}

func (s deskSessions) HeldElsewhere(id string) bool {
	return s.d.heldElsewhere(id)
}

func (s deskSessions) Watch(tell func() tea.Cmd) func() { return s.d.registry.watch(tell) }
func (s deskSessions) Version() uint64                  { return s.d.sessionsVersion() }

func (s deskSessions) Name(id, title, first string) string { return s.d.nameFor(id, title, first) }

// nameFor returns the sanitized display name for a session from its window, title, preview, or assigned number.
func (d *desk) nameFor(id, title, first string) string {
	title, first = safeLine(title), safeLine(first)
	if c := d.showing(id); c != nil {
		return c.nameWith(title)
	}
	if live := d.registry.of(id); live != nil {
		title = cmp.Or(title, safeLine(live.GetTitle()))
		if live.GetRelation() == relationSubagent {
			first = cmp.Or(first, safeLine(live.GetGoal()))
		}
	}
	return sessionTitle(title, cmp.Or(first, d.registry.previews[id]), func() string {
		if n, ok := d.numbers[id]; ok {
			return "Session " + strconv.Itoa(n)
		}
		return "Untitled session"
	})
}

// stored converts a tui.Owner to a sessionsv1.Owner.
func stored(owner *tui.Owner) *sessionsv1.Owner {
	if owner == nil {
		return nil
	}
	return &sessionsv1.Owner{Process: owner.Process, Pid: owner.Pid, Purpose: owner.Purpose, Host: owner.Host, Here: owner.Here}
}

// swap replaces window c with a new window for session and seeds its composer with text.
func (d *desk) swap(c *chat, session *sessionsv1.Session, text string) tea.Cmd {
	c.swapping = true
	next := d.start(session, "")
	var cmds []tea.Cmd
	if text != "" {
		cmds = append(cmds, next.composer.SetValue(text))
	}
	return tea.Batch(append(cmds, d.kit.WM.Replace(c, next))...)
}

// report populates the status bar with session tabs, voice status, active session dials, and the active profile.
func (d *desk) report(status *wm.Status) {
	d.entries(status)
	d.voice.dial(status)
	d.statusDials(status)
	if d.here != "" {
		status.Dials = append(status.Dials, wm.Segment{Text: "@" + d.here, Style: wm.Dim, Action: "open.profiles"})
	}
}

// Reports whether launch flags were already sent for id and marks it as sent.
func (d *desk) told(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	told := d.launched[id]
	d.launched[id] = true
	return told
}
