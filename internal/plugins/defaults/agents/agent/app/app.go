package app

import (
	"encoding/json"
	"maps"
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
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/references/v1/referencesv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of past sessions
const sessionsScreen = "sessions"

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
	// What completes the @ references typed in a prompt
	references referencesv1connect.ReferencesServiceClient
	// What plugins dock above the prompt of a chat for its session
	docks []toolsapp.Dock
	// What runs a line a person types after a mark of its own, such as a line of their shell after !
	liners []toolsapp.Liner
	// What plugins show around the transcript of the chat in view, the one focused last, kept drawn until one of them changes
	around *toolsapp.Surround
	front  *chat
	// Values of the settings the tool views read, by key, and a count that moves as one of them changes, which draws the transcripts again
	shown     map[string]string
	shownRead int
	chats     []*chat
	opened    int
	// Id of this window, which the server counts the sessions it holds open by
	client string
	// Sessions chats here left running on the server, by id, with the label notices name them by and the profile each runs on, and what
	// every open session did at the last look
	left   map[string]leftSession
	phases map[string]string
	// Open sessions no window here shows
	unseen int
	// Words of the dial that counts them, as last made
	unseenSaid unseenWords
	// This terminal keeps a breadcrumb of the session it shows, to continue it there
	crumbs bool
	// The session the app was launched to resume is open, whether the first chat shows the newest session of its profile (resume.go), and
	// whether chats of the windows the last run kept came back, which are the app's start in place of a new chat
	resumed, resumeLast, reopened bool
	// The look at what the server's open sessions do is running
	polling bool
	// What the launch of the app asked of the sessions it starts or resumes, and the sessions told so already
	asked    *agentlaunch.Asked
	mu       sync.Mutex
	launched map[string]bool
	// Speech of this machine, whose players and wake engines voice input runs on, and voice input itself
	speech *speech.Speech
	voice  *voicing
	// The goal line each open chat shows above its prompt as last drawn, with what it was drawn for
	goalLines map[*chat]goalLine
	// The question each session whose account ran out shows, by the session's id, while it shows
	exhausts map[string]*cards.Hub
	// Reply summary is off, so no line closes a reply (summary.go)
	unsummed bool
	// Folder the messages put aside in each session are kept in (stash.go), empty keeping them in memory
	stashes string
	// How the chats show their transcripts and status lines, as Chat display says (display.go)
	display displaying
	// What the chats do while the agent works, as While it works says (working.go)
	works works
	// Profile the window started on, which a command line coming back to a session names no other, and the sessions written to that its
	// chats left, which the summary as the app quits tells of (parting.go)
	home    string
	visited visits
	// The tip of a long tool was told, or is being, since the window opened (tips.go)
	tipping bool
}

func Register(registry *app.Registry, views *toolsapp.Registry, asked *agentlaunch.Asked, sp *speech.Speech) {
	views.Register(delegateView{})
	registry.Register(&desk{views: views, asked: asked, launched: map[string]bool{}, speech: sp, goalLines: map[*chat]goalLine{},
		exhausts: map[string]*cards.Hub{}})
}

func (d *desk) Screens(conn *connect.Client) []tui.Screen {
	d.sessions = sessionsv1connect.NewSessionServiceClient(conn)
	d.agents = agentv1connect.NewAgentServiceClient(conn)
	d.slash = slashv1connect.NewSlashServiceClient(conn)
	d.providers = providerv1connect.NewProviderServiceClient(conn)
	d.settings = configv1connect.NewConfigServiceClient(conn)
	d.tools = toolsv1connect.NewToolServiceClient(conn)
	d.references = referencesv1connect.NewReferencesServiceClient(conn)
	d.client = windowID()
	d.docks = d.views.Docks(conn)
	d.liners = d.views.Lines(conn)
	d.around = toolsapp.NewSurround(d.views.Ambients(conn))
	d.left, d.phases, d.shown = map[string]leftSession{}, map[string]string{}, map[string]string{}
	d.stashes = stashFolder()
	d.voice = d.voicing(conn, d.speech)
	follows := map[string]func(*tui.Kit, string) tea.Cmd{sessionsconfig.TerminalContinue: d.follow, sessionsconfig.ResumeLast: d.followResume,
		speechconfig.Input:      func(kit *tui.Kit, value string) tea.Cmd { return d.at(kit).voice.follow(value) },
		agentconfig.TurnSummary: d.followSummary, profileconfig.Active: d.started}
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
	// The chats follow how Chat display shows them
	maps.Copy(follows, d.displayFollows())
	maps.Copy(follows, d.worksFollows())
	chatPlaces := map[string]string{approvalContext: "approvals", questionContext: "agent's questions", rewindContext: "rewind list",
		spawnContext: "spawn tree"}
	return append([]tui.Screen{
		{
			ID:      "chat",
			Group:   tui.GroupSessions,
			Order:   10,
			Title:   "New chat",
			Short:   "Open a new chat on this profile or another",
			Keys:    []string{"alt+n"},
			Actions: slices.Concat(approvalKeys, questionKeys, rewindKeys, dockKeys, compactKeys, pasteKeys, spawnKeys, voiceKeys, leading),
			Where:   chatPlaces,
			Startup: true,
			Suggest: true,
			Follows: follows,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				d.at(kit)
				reopened := d.reopened
				d.reopened = false
				// A session the launch named opens, in the chat that shows it already where the windows of the last run brought one back
				if id := sessions.Resumed(kit.Env.Ctx); id != "" && !d.resumed {
					d.resumed = true
					return tea.Batch(d.begin(), d.open(&sessionsv1.Session{Id: id}))
				}
				// The chats the windows of the last run brought back are the app's start, no new chat opened beside them
				if reopened && argument == "" {
					return d.begin()
				}
				name, _ := profile.Split(argument)
				first := d.opened == 0
				c := d.start(nil, name)
				// The first chat of the window shows the newest session of its profile while Open the newest session says so (resume.go)
				if first && d.resumeLast && argument == "" {
					return tea.Batch(d.begin(), kit.WM.OpenHere(c), c.resumeNewest())
				}
				return tea.Batch(d.begin(), kit.WM.OpenHere(c))
			},
			// A chat of the windows the last run kept, made again on the session it showed; one that showed none comes back as no window
			Reopen: func(kit *tui.Kit, key string, state json.RawMessage) wm.Card {
				var st chatState
				if !strings.HasPrefix(key, "chat:") || json.Unmarshal(state, &st) != nil || st.Session == "" {
					return nil
				}
				d.at(kit)
				d.reopened = true
				return d.start(&sessionsv1.Session{Id: st.Session, Profile: st.Profile}, "")
			},
		},
		// The page of Voice, which the voice input of this app is shown and set up on
		speechapp.Screen(conn, d.speech, d.voice.mode),
		// The commands of Voice, whose area the palette lists: /voice and /wake, then /recognition and /speech, more names of /voice that
		// the slash list leaves out and that open their pages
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
			Usage:   "[@profile] [words to search]",
			Keys:    []string{"alt+s"},
			Actions: sessionsKeys,
			Where:   map[string]string{sessionsContext: "sessions"},
			Suggest: true,
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				from, _ := kit.Focused().(*chat)
				named, argument := profile.Split(argument)
				browse := &browser{desk: d.at(kit), from: from, profile: named}
				// One long word is taken for a session id, which opens straight away when one matches
				if words := strings.Fields(argument); len(words) == 1 && len(words[0]) >= 16 && from != nil {
					return tea.Batch(d.begin(), browse.resume(words[0]))
				}
				return tea.Batch(d.begin(), browse.open(argument))
			},
		},
		{
			ID:    "model",
			Group: tui.GroupModels,
			Order: 10,
			Title: "Model",
			Short: "Switch the model of this chat",
			Keys:  []string{"alt+m"},
			// The job /model opens: the model of the chat in hand, or of new chats with no chat in hand
			Open: func(kit *tui.Kit, _ string) tea.Cmd {
				if target, ok := kit.Focused().(*chat); ok {
					cmd, _ := target.model("")
					return cmd
				}
				return kit.Open(agentScreen, jobModel)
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

// Opens a chat of the session, or of a session to be made on the profile
func (d *desk) start(session *sessionsv1.Session, named string) *chat {
	d.opened++
	c := newChat(d, "chat:"+strconv.Itoa(d.opened), session, named)
	d.adopt(c)
	d.chats = append(d.chats, c)
	return c
}

func (d *desk) closed(c *chat) tea.Cmd {
	d.chats = slices.DeleteFunc(d.chats, func(open *chat) bool { return open == c })
	delete(d.goalLines, c)
	delete(d.display.own, c)
	if d.front == c {
		d.front = nil
	}
	// What the summary as the app quits says of its session is kept, when the person wrote to it here
	d.remembered(c)
	// Voice lets go of the window: a recording into it ends with its setting kept, and its reply is no longer read aloud
	return d.voice.closed(c)
}

// Lets go of what the app holds as it exits: the microphone, the speakers and the wake word
func (d *desk) Close() error {
	if d.voice != nil {
		d.voice.close()
	}
	return nil
}

// Opens the session in a window of its own, or focuses the window that already shows it
func (d *desk) open(session *sessionsv1.Session) tea.Cmd {
	for _, c := range d.chats {
		if c.id == session.GetId() {
			return d.kit.WM.Focus(c)
		}
	}
	return d.kit.WM.OpenHere(d.start(session, ""))
}

// What the chats and voice show on the bar, asked for on every frame: a chat that is idle and read changes no lane, so only the chats that
// work or hold an unread reply are looked up in the spaces
func (d *desk) report(status *wm.Status) {
	for _, c := range d.chats {
		signal := wm.Idle
		switch {
		case c.log.busy:
			signal = wm.Working
		case c.unseen:
			signal = wm.Fresh
		}
		if signal == wm.Idle {
			continue
		}
		space := d.kit.WM.WorkspaceOf(c)
		if space == nil {
			continue
		}
		if lane := status.Lanes[space]; signal > lane.Signal {
			lane.Signal = signal
			status.Lanes[space] = lane
		}
	}
	d.voice.dial(status)
	d.dial(status)
	d.statusDials(status)
	d.retitle()
	d.restate()
}

// Whether the session was told already what the launch of the app asked of it, which the first message this app sends it carries
func (d *desk) told(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	told := d.launched[id]
	d.launched[id] = true
	return told
}
