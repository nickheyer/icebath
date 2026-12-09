package app

import (
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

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

// sessionsScreen and waitingScreen are the screen IDs for the sessions list and for the session that waits for the user
const (
	sessionsScreen = "sessions"
	waitingScreen  = "waiting"
)

// readOnlyContext is the keymap context for a window that shows a session run by another terminal or by the server
const readOnlyContext = "session.readonly"

// sessionKeys are the session window actions: choosing the session model, and cloning a session that this terminal may not write
var sessionKeys = []keys.Action{
	{ID: "session.model", Context: keys.Session, Label: "model", Doc: "Choose this session's model"},
	{ID: "session.clone", Context: readOnlyContext, Label: "clone", Doc: "Clone this session into a new session in this terminal",
		Default: []string{"enter"}},
}

type desk struct {
	// Sections and settings the pages inside the areas were last made of, read off the UI loop
	pagesRead pagesListings
	kit       *tui.Kit
	sessions  sessionsv1connect.SessionServiceClient
	agents    agentv1connect.AgentServiceClient
	slash     slashv1connect.SlashServiceClient
	providers providerv1connect.ProviderServiceClient
	settings  configv1connect.ConfigServiceClient
	tools     toolsv1connect.ToolServiceClient
	views     *toolsapp.Registry
	// references completes the @ references typed in a prompt
	references referencesv1connect.ReferencesServiceClient
	// docks are the views that plugins dock above the prompt in a window, for the session in that window
	docks []toolsapp.Dock
	// liners run a line that a user types after a liner mark, such as a shell line after !
	liners []toolsapp.Liner
	// around draws plugin views around the transcript in the last focused window, and keeps those rows until a plugin view changes
	around *toolsapp.Surround
	front  *chat
	// Values of the settings the tool views read, by key, and a count that moves as one of them changes, which draws the transcripts again
	shown     map[string]string
	shownRead int
	// chats has the session windows, each added when a window opens its session. opened counts the windows created and the plain names
	// given to sessions not shown in any window (numbers, by id), so each plain name "Session N" is used once. windows changes as windows
	// open and close, and restated changes each time the bar is asked to restate its contents.
	chats    []*chat
	opened   int
	numbers  map[string]int
	windows  int
	restated uint64
	// registry has the sessions the server runs. fresh marks, by ID, each session that belongs to this terminal and has a reply that
	// finished while no front window showed the session. owned has the ID for each active session that belongs to this terminal (ours), and
	// kept has the last live state for each owned session that a swap took out of its window. hidden has the sessions the user explicitly
	// hid from the top bar, ending has the sessions that /clear is ending so Ongoing does not insert them again while End settles, and
	// familyID assigns each root conversation a stable monotonic color slot.
	registry   *registry
	fresh      map[string]bool
	owned      map[string]bool
	kept       map[string]*agentv1.LiveSession
	hidden     map[string]bool
	ending     map[string]bool
	familyID   map[string]int
	nextFamily int
	// processID and processStart identify this terminal process, so concurrent terminals do not reopen the active chat windows that another
	// terminal owns, while a relaunch reopens the chat windows from its earlier run
	processID    string
	processStart int64
	// booted reports whether the first window opened or the windows from the last run came back, and resumeLast reports whether the first
	// window shows the latest profile session (resume.go)
	booted, resumeLast bool
	// crumbs reports whether this terminal keeps a breadcrumb for the front session, so a later launch here can continue that session
	crumbs bool
	// asked has the launch flags for the sessions that the app starts or resumes, and launched marks each session that already received them
	asked    *agentlaunch.Asked
	mu       sync.Mutex
	launched map[string]bool
	// speech runs the players and wake engines on this machine that voice input uses, and voice is the voice input itself
	speech *speech.Speech
	voice  *voicing
	// Reply summary is off, so no line closes a reply (summary.go)
	unsummed bool
	// stashes is the folder for the messages stashed in each session (stash.go). When it is empty, the stash stays in memory
	stashes string
	// display sets how the windows show their transcripts and status lines, following the Session display settings (display.go)
	display displaying
	// works sets what the windows do while the agent works, following the Notifications settings (working.go)
	works works
	// home is the starting profile for this terminal, and here is the current profile. visited lists each session that the user messaged
	// from a window that later closed, for the summary that the app shows when it quits (parting.go)
	home, here string
	visited    visits
	// tipping reports whether a window has shown the long tool tip, or started to show it, since the app opened (tips.go)
	tipping bool
	// Name of this computer, which tells a process here from one on another computer
	host string
}

func Register(registry *app.Registry, views *toolsapp.Registry, asked *agentlaunch.Asked, sp *speech.Speech) {
	views.Register(delegateView{})
	registry.Register(&desk{views: views, asked: asked, launched: map[string]bool{}, speech: sp,
		display: displaying{fields: agentconfig.FieldNames(), folds: display.FoldDetail}})
}

func (d *desk) Screens(conn *connect.Client) []tui.Screen {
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
	d.familyID = map[string]int{}
	d.processID = strconv.Itoa(os.Getpid()) + "-" + strs.Random(6)
	d.processStart, _ = proc.StartTime(os.Getpid())
	d.host = hostName()
	d.stashes = stashFolder()
	d.voice = d.voicing(conn, d.speech)
	follows := map[string]func(*tui.Kit, string) tea.Cmd{sessionsconfig.TerminalContinue: d.follow, sessionsconfig.ResumeLast: d.followResume,
		speechconfig.Input:      func(kit *tui.Kit, value string) tea.Cmd { return d.at(kit).voice.follow(value) },
		agentconfig.TurnSummary: d.followSummary, profileconfig.Active: d.started}
	// Empty or stranded session windows re-check provider readiness immediately when a provider or default model changes.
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
	// Voice input follows the settings it reads as they change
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
	// The windows follow how Session display shows them
	maps.Copy(follows, d.displayFollows())
	maps.Copy(follows, d.worksFollows())
	chatPlaces := map[string]string{approvalContext: "approvals", questionContext: "agent's questions", rewindContext: "rewind list",
		spawnContext: "subagents", readOnlyContext: "a session another terminal runs", limitContext: "account limit", factsContext: "session facts"}
	chatKeys := slices.Concat(approvalKeys, questionKeys, rewindKeys, dockKeys, compactKeys, pasteKeys, spawnKeys, voiceKeys, sessionKeys, leading)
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
			// Start gives the kit the session desk, which every screen uses to open and clone sessions and to describe session owners.
			// When the app starts, it also opens the stream of server sessions, reads server notices and watches for the computer waking
			// from sleep
			Start: func(kit *tui.Kit) tea.Cmd {
				d.at(kit)
				kit.SetSessionDesk(deskSessions{d})
				return tea.Batch(d.registry.follow(), d.hear(), d.watchWakes())
			},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				d.at(kit)
				name, _ := profile.Split(argument)
				// At app start, Open shows the session that the launch named. Otherwise it keeps the windows that came back from the last
				// run, then opens the latest profile session when Resume latest is on, then a new session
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
			// A window from a previous launch (or an in-process reconnect), made again on the session it showed. Chat windows that belong to
			// another terminal process still running right now are skipped so concurrent terminals stay isolated.
			Reopen: func(kit *tui.Kit, key string, state json.RawMessage) wm.Card {
				var st chatState
				if json.Unmarshal(state, &st) != nil || st.Session == "" {
					return nil
				}
				if d.heldByAnotherLiveProcess(st) {
					return nil
				}
				d.at(kit)
				return d.start(&sessionsv1.Session{Id: st.Session, Profile: st.Profile, ConversationId: st.Conversation}, "")
			},
		},
		// The Voice page shows and sets up voice input for this app
		speechapp.Screen(conn, d.speech, d.voice.mode),
		// The Voice commands, which the palette lists in the Voice area: /voice and /wake, then /recognition and /speech. The last two are
		// more names for /voice that the slash list leaves out, and they open their own pages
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
			Short:   "Find a session and open, rename or archive it",
			Slash:   []string{"sessions", "switch", "session"},
			Usage:   "[@profile] [active | words to search]",
			Actions: sessionsKeys,
			Where:   map[string]string{sessionsContext: "sessions"},
			Suggest: true,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				d.at(kit)
				from, _ := kit.Focused().(*chat)
				named, argument := profile.Split(argument)
				// One long word is taken for a session id, which opens straight away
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
	if d.kit == nil {
		d.kit = kit
		kit.Report(d.report)
	}
	return d
}

// restatus makes the bar ask this plugin for its status again, and moves the count that keys the cached rows for this terminal's
// sessions.
func (d *desk) restatus() {
	d.restated++
	if d.kit != nil {
		d.kit.Restatus()
	}
}

// start makes a window for the session, or for a new session on the profile. The desk knows the window once a window holds it. The
// window's number gives its plain name "Session N" until its session has a title or a first message. A session that had a number on the
// bar keeps that number in its window.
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

// hold adds c to the open chats once an app window shows it, and asks the bar to restate its status
func (d *desk) hold(c *chat) {
	if !slices.Contains(d.chats, c) {
		d.chats = append(d.chats, c)
		d.windows++
		d.restatus()
	}
}

// closed releases the chat c after its window closes
func (d *desk) closed(c *chat) tea.Cmd {
	d.chats = slices.DeleteFunc(d.chats, func(open *chat) bool { return open == c })
	d.windows++
	if c.id != "" {
		if c.swapping && !c.readOnly() && c.log.state.GetRelation() != relationSubagent {
			d.owned[c.id] = true
			if c.conversation != "" {
				d.owned[c.conversation] = true
			}
			if live := d.registry.of(c.id); live != nil {
				d.kept[c.id] = live
			} else {
				// The desk keeps an idle fallback until the next Ongoing update settles, so stale busy and waiting flags never freeze.
				snap := c.live()
				snap.Busy, snap.Waiting = false, false
				d.kept[c.id] = snap
			}
		} else {
			ids := append([]string{c.id, c.conversation}, c.lineage...)
			d.forget(ids...)
		}
	}
	if d.front == c {
		d.front = nil
		d.terminal()
	}
	d.restatus()
	// The desk keeps the session visit for the summary that the app shows when it quits, if the user wrote to the session from this window
	d.remembered(c)
	// Voice input releases the window: a recording into the window ends without changing the voice input setting, and the window reply is
	// no longer read aloud
	return d.voice.closed(c)
}

// Close releases the microphone, the speakers and the wake word when the app exits
func (d *desk) Close() error {
	if d.voice != nil {
		d.voice.close()
	}
	return nil
}

// showing returns the chat that shows the session with the given ID, conversation ID or draft key, or nil when no chat shows it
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

// openSession opens the session in its own window, or focuses the window that already shows it. An empty profile name means the terminal
// profile. The server resolves the session first, so a session that continued in a newer session opens at the newer session
func (d *desk) openSession(name, id string) tea.Cmd {
	if c := d.showing(id); c != nil {
		return d.kit.WM.Focus(c)
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true, Profile: name})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("The session could not be opened. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return d.show(response.GetSession())
		}
	})
}

// openSessionBeside opens the session in its own tiled window beside existing windows (used when inspecting a subagent so the parent
// stays visible).
func (d *desk) openSessionBeside(name, id string) tea.Cmd {
	if c := d.showing(id); c != nil {
		return d.kit.WM.Focus(c)
	}
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Resolve(ctx, &sessionsv1.ResolveRequest{Ref: id, Tip: true, Profile: name})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("The session could not be opened. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return d.openBeside(response.GetSession())
		}
	})
}

// show focuses an open window for the session, opens subagents beside their parent, reuses empty draft windows, or opens a new window.
func (d *desk) show(session *sessionsv1.Session) tea.Cmd {
	if session != nil {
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
		delete(d.ending, session.GetId())
		delete(d.ending, session.GetConversationId())
		if d.unhide(session.GetId(), session.GetConversationId()) {
			d.restatus()
		}
	}
	return d.kit.WM.OpenOrFocus(d.start(session, ""))
}

// cloneSession clones the session in the named profile into a new session for this terminal and opens the clone
func (d *desk) cloneSession(name, id string) tea.Cmd {
	ctx := d.kit.Env.Ctx
	return tui.Async(func() func() tea.Cmd {
		response, err := d.sessions.Branch(ctx, &sessionsv1.BranchRequest{Id: id, Profile: name, Source: "tui"})
		return func() tea.Cmd {
			if err != nil {
				return d.kit.WM.Toast("The session could not be cloned. "+lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			if cloned := response.GetSession(); cloned != nil && cloned.GetId() != "" {
				d.owned[cloned.GetId()] = true
			}
			return d.show(response.GetSession())
		}
	})
}

// One line that says who runs the session when this terminal may not write it, empty when it may: no live process runs it, or the
// server that answers runs it for this terminal
func (d *desk) runByOf(id string, owner *sessionsv1.Owner) string {
	live := d.registry.of(id)
	switch {
	case owner.GetProcess() != "" && !owner.GetHere():
		return runBy(owner, live.GetHolder(), d.host)
	case live != nil && !live.GetMine():
		return runBy(owner, live.GetHolder(), d.host)
	}
	if c := d.showing(id); c != nil && c.readOnly() {
		return c.runBy()
	}
	return ""
}

// runnerOf returns a few words for who runs the session when this terminal may not write it, in the form that a list state column shows.
// It is empty when this terminal may write the session
func (d *desk) runnerOf(id string, owner *sessionsv1.Owner) string {
	live := d.registry.of(id)
	switch {
	case owner.GetProcess() != "" && !owner.GetHere():
		return runner(owner, "")
	case live != nil && !live.GetMine():
		return runner(owner, live.GetHolder())
	}
	if c := d.showing(id); c != nil && c.readOnly() {
		if c.log.state == nil && c.foreign {
			return runner(c.foreignOwner, c.foreignHolder)
		}
		return runner(c.log.state.GetOwner(), c.log.state.GetHolder())
	}
	return ""
}

// deskSessions is the desk view that every screen reaches through the kit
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
	live := s.d.registry.of(id)
	return live != nil && !live.GetMine() && live.GetHolder() != ""
}

func (s deskSessions) Watch(tell func() tea.Cmd) func() { return s.d.registry.watch(tell) }
func (s deskSessions) Version() uint64                  { return s.d.sessionsVersion() }

func (s deskSessions) Name(id, title, first string) string { return s.d.nameFor(id, title, first) }

// nameFor returns the name for a session that a screen read: the name of the window that shows it, otherwise the one name (sessionTitle)
// from the title given or the server's title, from the first message given or the first message read for the bar, or the session's plain
// name. Each text is stored, so it goes through safeLine before it is picked, and a text with nothing left after that gives way to the next.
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
	return sessionTitle(title, cmp.Or(first, d.registry.previews[id]), d.numberOf(id))
}

// stored converts the owner that a screen read into the session store owner, or returns nil when owner is nil
func stored(owner *tui.Owner) *sessionsv1.Owner {
	if owner == nil {
		return nil
	}
	return &sessionsv1.Owner{Process: owner.Process, Pid: owner.Pid, Purpose: owner.Purpose, Host: owner.Host, Here: owner.Here}
}

// swap replaces the window c with a new window on the session and puts the text in the new window prompt. The session in the replaced
// window keeps running where it ran
func (d *desk) swap(c *chat, session *sessionsv1.Session, text string) tea.Cmd {
	c.swapping = true
	next := d.start(session, "")
	var cmds []tea.Cmd
	if text != "" {
		cmds = append(cmds, next.composer.SetValue(text))
	}
	return tea.Batch(append(cmds, d.kit.WM.Replace(c, next))...)
}

// report fills the bar status for this plugin, and the bar calls it again only after restatus. It shows the sessions for this terminal,
// the voice dial, the front session facts while the status line sits on the bar, and this terminal's active profile
func (d *desk) report(status *wm.Status) {
	d.entries(status)
	d.voice.dial(status)
	d.statusDials(status)
	if d.here != "" {
		status.Dials = append(status.Dials, wm.Segment{Text: "@" + d.here, Style: wm.Dim, Action: "open.profiles"})
	}
}

// told reports whether the session already received the launch flags, and records that it has them. The first message that this app
// sends to a session carries the launch flags
func (d *desk) told(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	told := d.launched[id]
	d.launched[id] = true
	return told
}
