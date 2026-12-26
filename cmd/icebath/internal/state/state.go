// Package state connects the terminal UI to an icebath server over the public icebath Go SDK and generated ConnectRPC clients,
// exposing reactive Matrix stores for sessions, the active transcript, interactive asks, background processes, widgets, and notices.
package state

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"

	"github.com/lotekrelay/icebath/v2"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	referencesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/references/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/references/v1/referencesv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1/slashv1connect"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	terminalv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
)

// Phase is the connection lifecycle state.
type Phase uint8

const (
	PhaseConnecting Phase = iota
	PhaseConnected
	PhaseFailed
)

// Link describes the active server connection shown in the top chrome.
type Link struct {
	Phase             Phase
	Error             string
	Server            string
	Local             bool
	Profile           string
	Fell              string
	FellReason        string
	Answers           bool
	Update            string
	SetupDue          bool
	SetupSaid         string
	Revision          uint64
	ProfileSwitchSeq  uint64
	SwitchRollbackSeq uint64
	updateSeq         uint64
}

// Where returns a concise connection label for the status bar.
func (l Link) Where() string {
	switch l.Phase {
	case PhaseConnecting:
		return "connecting"
	case PhaseFailed:
		return "offline"
	}
	if l.Server == "" {
		return "in-proc"
	}
	if l.Local {
		return "local"
	}
	return l.Server
}

// SessionSummary merges stored metadata with live agent status for the sidebar list.
type SessionSummary struct {
	ID       string
	ParentID string
	Title    string
	Profile  string
	Model    string
	Provider string
	Updated  time.Time
	Messages int64
	Busy     bool
	Waiting  bool
	Failed   bool
	Activity string
	Pinned   bool
	Archived bool
	Depth    int32
}

// SessionView holds an immutable snapshot of the currently open conversation.
type SessionView struct {
	ID              string
	Title           string
	Settled         bool
	Busy            bool
	Activity        string
	Latency         float64
	Rate            float64
	Entries         []icebath.Entry
	DraftText       string
	DraftReasoning  string
	Approvals       []*agentv1.Approval
	Questions       *agentv1.Questions
	Queue           *agentv1.Queue
	State           *agentv1.State
	Todos           *agentv1.Todos
	Subagents       []*agentv1.Subagent
	Sides           []*agentv1.SideResult
	Progress        map[string]*agentv1.Progress
	Risks           map[string]*agentv1.ToolRisk
	Failure         *agentv1.Failure
	Exhausted       *agentv1.AccountExhausted
	SignIn          *agentv1.SignIn
	ChatInfo        *agentv1.ChatResponse
	Attached        []*agentv1.Staged
	Control         *agentv1.SessionControl
	TakenPrompt     string
	TakenSeq        uint64
	Revision        uint64
	EntriesRev      uint64
	SubagentRev     uint64
	NewSessionRev   uint64
	ManualSwitchSeq uint64
	sessionGen      uint64
}

// GlobalAskKind identifies a sessionless prompt waiting for user input.
type GlobalAskKind uint8

const (
	AskSudo GlobalAskKind = iota
	AskBrowserCode
	AskSkillSecret
	AskMCPConnect
)

// GlobalAsk represents a pending sessionless prompt (sudo, browser code, skill secret, or MCP connection).
type GlobalAsk struct {
	Key         string
	ID          string
	Kind        GlobalAskKind
	Title       string
	Detail      string
	Hint        string
	Secret      bool
	Again       bool
	MCP         *mcpv1.Operation
	SecretScope string
}

// ActiveWidget holds the live view of an opened extension widget.
type ActiveWidget struct {
	Key    string
	Title  string
	View   *protocolv1.WidgetView
	Error  string
	Run    *icebath.WidgetRun
	Cancel context.CancelFunc
	widget *extensionsv1.Widget
	cols   int
	rows   int
}

// Notice is a transient status or error notification emitted for the toast system.
type Notice struct {
	ID    uint64
	Level string // "info", "success", "warning", "error"
	Title string
	Text  string
}

// UIAction is emitted when a server slash command asks the UI to navigate or open a widget.
type UIAction struct {
	Seq              uint64
	ProfileSwitchSeq uint64
	Kind             slashv1.UiActionKind
	Target           string
	Argument         string
	Extension        string
}

// VoiceState reports push-to-talk voice conversation state.
type VoiceState struct {
	Active  bool
	Stage   string
	Partial string
	Error   string
	seq     uint64
}

// WakeInstallState reports progress for an active wake-word engine install.
type WakeInstallState struct {
	Active bool
	Engine string
	Step   string
}

const (
	// widgetCols matches the inspector's inner card width so widgets do not clip on the right.
	widgetCols = 28
	widgetRows = 12
)

// App owns the icebath.Client connection and all reactive Matrix stores.
type App struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu                 sync.Mutex
	switchMu           sync.Mutex
	client             *icebath.Client
	sessionStop        func()
	sessionCtx         context.Context
	sessionFol         *icebath.SessionFollower
	sessionGen         uint64
	codeStop           context.CancelFunc
	codeSeq            uint64
	codeSess           string
	sudoStop           context.CancelFunc
	sudoSeq            uint64
	mcpStop            context.CancelFunc
	mcpSeq             uint64
	secretStop         context.CancelFunc
	secretSeq          uint64
	widgetsStop        context.CancelFunc
	voiceConv          *icebath.Conversation
	voiceCancel        context.CancelFunc
	voiceSeq           uint64
	wakeInstallCancel  context.CancelFunc
	wakeInstallSeq     uint64
	storedSess         []*sessionsv1.Session
	liveSess           map[string]*agentv1.LiveSession
	sudoAsks           map[string]*terminalv1.SudoAsk
	codeAsks           map[string]*browserv1.CodeAsk
	secretAsks         map[string]*skillsv1.SecretAsk
	mcpOps             map[string]*mcpv1.Operation
	widgets            map[string]*ActiveWidget
	localCat           localCatalogSync
	lastSlashDir       string
	slashSeq           uint64
	chatInfoSeq        uint64
	sessionsSeq        uint64
	sessionsPublishSeq uint64
	processesSeq       uint64
	asksPublishSeq     uint64
	widgetsPublishSeq  uint64
	widgetsCatalogSeq  uint64
	lastResizeSID      string
	lastResizeCols     int
	lastResizeRows     int
	resizeSeq          uint64
	takenSeq           uint64
	noticeSeq          uint64
	actionSeq          uint64
	sessionRev         uint64
	entriesRev         uint64
	hadProgress        bool
	cachedRisks        map[string]*agentv1.ToolRisk
	cachedRisksGen     uint64
	subagentRev        uint64
	newSessRev         uint64
	manualSwitchSeq    uint64
	linkRev            uint64
	linkUpdateSeq      uint64
	profile            string
	profileSwitchSeq   uint64
	switchRollbackSeq  uint64
	sawInitialJoin     bool
	skipInitialJoin    bool
	profileSwitching   int
	switchDeferred     deferredSwitchEvents
	skipSwitchProfiles map[string]int
	skipSwitchJoins    int

	Link            *m.Store[Link]
	Sessions        *m.Store[[]SessionSummary]
	IncludeArchived *m.Store[bool]
	Active          *m.Store[SessionView]
	Asks            *m.Store[[]GlobalAsk]
	Processes       *m.Store[[]*terminalv1.Process]
	Widgets         *m.Store[[]*extensionsv1.Widget]
	WidgetsRev      *m.Store[uint64]
	OpenWids        *m.Store[[]*ActiveWidget]
	SlashCmds       *m.Store[[]*slashv1.Command]
	Voice           *m.Store[VoiceState]
	WakeInstall     *m.Store[WakeInstallState]
	Notices         *m.Store[[]Notice]
	Actions         *m.Store[UIAction]
	LocalCatalog    *m.Store[LocalCatalogState]
}

// New creates a disconnected App and starts connecting in the background.
func New(parent context.Context) *App {
	ctx, cancel := context.WithCancel(parent)
	a := &App{
		ctx:             ctx,
		cancel:          cancel,
		liveSess:        make(map[string]*agentv1.LiveSession),
		sudoAsks:        make(map[string]*terminalv1.SudoAsk),
		codeAsks:        make(map[string]*browserv1.CodeAsk),
		secretAsks:      make(map[string]*skillsv1.SecretAsk),
		mcpOps:          make(map[string]*mcpv1.Operation),
		widgets:         make(map[string]*ActiveWidget),
		Link:            m.NewStore(Link{Phase: PhaseConnecting}),
		Sessions:        m.NewStore[[]SessionSummary](nil),
		IncludeArchived: m.NewStore(false),
		Active:          m.NewStore(SessionView{}),
		Asks:            m.NewStore[[]GlobalAsk](nil),
		Processes:       m.NewStore[[]*terminalv1.Process](nil),
		Widgets:         m.NewStore[[]*extensionsv1.Widget](nil),
		WidgetsRev:      m.NewStore[uint64](0),
		OpenWids:        m.NewStore[[]*ActiveWidget](nil),
		SlashCmds:       m.NewStore[[]*slashv1.Command](nil),
		Voice:           m.NewStore(VoiceState{}),
		WakeInstall:     m.NewStore(WakeInstallState{}),
		Notices:         m.NewStore[[]Notice](nil),
		Actions:         m.NewStore(UIAction{}),
		LocalCatalog:    m.NewStore(LocalCatalogState{}),
	}
	go a.connect()
	return a
}

// Close cancels all streams, closes active widgets/voice, and closes the underlying client.
func (a *App) Close() {
	a.cancel()
	a.mu.Lock()
	c := a.client
	a.client = nil
	if a.sessionStop != nil {
		a.sessionStop()
		a.sessionStop = nil
	}
	a.sessionCtx = nil
	a.sessionFol = nil
	if a.codeStop != nil {
		a.codeStop()
		a.codeStop = nil
	}
	a.codeSeq++
	a.codeSess = ""
	if a.sudoStop != nil {
		a.sudoStop()
		a.sudoStop = nil
	}
	a.sudoSeq++
	clear(a.sudoAsks)
	if a.mcpStop != nil {
		a.mcpStop()
		a.mcpStop = nil
	}
	a.mcpSeq++
	clear(a.mcpOps)
	if a.secretStop != nil {
		a.secretStop()
		a.secretStop = nil
	}
	a.secretSeq++
	clear(a.secretAsks)
	if a.widgetsStop != nil {
		a.widgetsStop()
		a.widgetsStop = nil
	}
	a.widgetsCatalogSeq++
	if cancel := a.cancelLocalCatalogLocked(); cancel != nil {
		cancel()
	}
	if a.voiceCancel != nil {
		a.voiceCancel()
		a.voiceCancel = nil
	}
	voiceConv := a.voiceConv
	a.voiceConv = nil
	a.voiceSeq++
	if a.wakeInstallCancel != nil {
		a.wakeInstallCancel()
		a.wakeInstallCancel = nil
	}
	a.wakeInstallSeq++
	for _, w := range a.widgets {
		if w.Cancel != nil {
			w.Cancel()
		}
		if w.Run != nil {
			w.Run.Close()
		}
	}
	a.widgets = nil
	a.mu.Unlock()
	if voiceConv != nil {
		_ = voiceConv.Close()
	}
	if c != nil {
		_ = c.Close()
	}
}

// Client returns the connected icebath.Client, or nil while connecting or offline.
func (a *App) Client() *icebath.Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.client
}

// Context returns the app's lifecycle context.
func (a *App) Context() context.Context { return a.ctx }

// CheckProfileSeq reports whether the app is still active, not mid-profile-switch,
// and still at the expected profile-switch sequence.
func (a *App) CheckProfileSeq(expected uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() == nil && a.profileSwitching == 0 && a.profileSwitchSeq == expected
}

// ProfileSwitchToken returns the current (profileSwitchSeq, switchRollbackSeq) pair
// and whether the app is active with no profile switch in flight.
func (a *App) ProfileSwitchToken() (switchSeq, rollbackSeq uint64, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		return a.profileSwitchSeq, a.switchRollbackSeq, false
	}
	return a.profileSwitchSeq, a.switchRollbackSeq, true
}

// CheckProfileStable reports whether the app is still active, not mid-profile-switch,
// and neither a committed switch nor a rolled-back switch has occurred since
// (expectedSwitchSeq, expectedRollbackSeq) was captured.
func (a *App) CheckProfileStable(expectedSwitchSeq, expectedRollbackSeq uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx.Err() == nil && a.profileSwitching == 0 && a.profileSwitchSeq == expectedSwitchSeq && a.switchRollbackSeq == expectedRollbackSeq
}

func (a *App) mutatorClient() (c *icebath.Client, profile string, switchSeq, rollbackSeq uint64, switching bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		return nil, "", a.profileSwitchSeq, a.switchRollbackSeq, true
	}
	return a.client, a.profile, a.profileSwitchSeq, a.switchRollbackSeq, false
}

func (a *App) activeSessionMutator() (c *icebath.Client, sid, profile string, switchSeq, rollbackSeq uint64, switching bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		return nil, "", "", a.profileSwitchSeq, a.switchRollbackSeq, true
	}
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	return a.client, sid, a.profile, a.profileSwitchSeq, a.switchRollbackSeq, false
}

func (a *App) checkSessionProfileScope(expectedProfileSeq, expectedRollbackSeq uint64, expectedSID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.profileSwitchSeq != expectedProfileSeq || a.switchRollbackSeq != expectedRollbackSeq {
		return false
	}
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	return sid == expectedSID
}

func cleanOneLine(s string) string {
	return strings.Join(strings.Fields(CleanText(s)), " ")
}

// Notify pushes a user-facing notification into the Notices store.
func (a *App) Notify(level, title, text string) {
	title = cleanOneLine(title)
	text = CleanText(text)
	if text == "" {
		return
	}
	a.Notices.Update(func(cur []Notice) []Notice {
		a.mu.Lock()
		a.noticeSeq++
		id := a.noticeSeq
		a.mu.Unlock()
		n := Notice{ID: id, Level: level, Title: title, Text: text}
		out := append(slices.Clone(cur), n)
		if len(out) > 40 {
			out = out[len(out)-40:]
		}
		return out
	})
}

// ErrorMessage extracts a clean sentence from a ConnectRPC refusal or Go error.
func ErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	if r, ok := icebath.RefusalOf(err); ok && r.Message != "" {
		return CleanText(r.Message)
	}
	var ce *connect.Error
	if errors.As(err, &ce) && ce.Message() != "" {
		return CleanText(ce.Message())
	}
	return CleanText(err.Error())
}

func (a *App) connect() {
	opts := icebath.ConnectOptions{
		Client: icebath.ClientOptions{
			Label:    icebath.Label{Name: "icebath", Kind: icebath.KindTUI},
			Answers:  true,
			Features: []string{icebath.FeatureWidgets, icebath.FeatureOpen},
			Events:   a.onClientEvent,
		},
	}
	c, err := icebath.Connect(a.ctx, opts)
	if err != nil {
		if a.ctx.Err() != nil {
			return
		}
		a.Link.Set(Link{Phase: PhaseFailed, Error: CleanCLIGuidance(ErrorMessage(err))})
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		_ = c.Close()
		return
	}
	a.client = c
	a.skipInitialJoin = !a.sawInitialJoin
	a.mu.Unlock()

	a.syncReach(c.Reach(), true)
	a.startFollowers(c)
}

type deferredSwitchEvents struct {
	joinedProfiles  map[string]int
	joinedBlank     int
	needFollowers   bool
	fellOrAnswers   bool
	reachNotice     string
	reachNoticeProf string
	profileSeen     bool
	profileFallback bool
	profileText     string
	profileEvProf   string
}

func (d *deferredSwitchEvents) recordJoin(profile string) {
	if profile == "" {
		d.joinedBlank++
		return
	}
	if d.joinedProfiles == nil {
		d.joinedProfiles = make(map[string]int)
	}
	d.joinedProfiles[profile]++
}

func (d *deferredSwitchEvents) hasAnyJoin() bool {
	return d.joinedBlank > 0 || len(d.joinedProfiles) > 0
}

func (d *deferredSwitchEvents) hasJoinFor(profiles ...string) bool {
	for _, p := range profiles {
		if p != "" && d.joinedProfiles[p] > 0 {
			return true
		}
	}
	return false
}

func (d *deferredSwitchEvents) hasAny() bool {
	return d.hasAnyJoin() || d.needFollowers || d.fellOrAnswers || d.profileSeen
}

func (d *deferredSwitchEvents) recordEvent(ev icebath.Event) {
	switch ev.Kind {
	case icebath.EventJoined:
		d.recordJoin(ev.Reach.Profile)
	case icebath.EventFell, icebath.EventAnswers:
		d.fellOrAnswers = true
		if ev.Text != "" {
			d.reachNotice = ev.Text
			d.reachNoticeProf = ev.Reach.Profile
		}
	case icebath.EventProfile:
		d.profileSeen = true
		if !strings.Contains(ev.Text, "was renamed") {
			d.profileFallback = true
		}
		d.profileText = ev.Text
		d.profileEvProf = ev.Reach.Profile
	}
}

func (a *App) onClientEvent(ev icebath.Event) {
	switch ev.Kind {
	case icebath.EventJoined, icebath.EventFell, icebath.EventAnswers, icebath.EventProfile:
		a.mu.Lock()
		c := a.client
		if c == nil {
			if ev.Kind == icebath.EventJoined {
				a.sawInitialJoin = true
			}
			a.mu.Unlock()
			return
		}
		switching := a.profileSwitching > 0
		startSwitchSeq := a.profileSwitchSeq
		if ev.Kind == icebath.EventJoined {
			if ev.Reach.Profile != "" && a.skipSwitchProfiles[ev.Reach.Profile] > 0 {
				a.skipSwitchProfiles[ev.Reach.Profile]--
				if a.skipSwitchProfiles[ev.Reach.Profile] == 0 {
					delete(a.skipSwitchProfiles, ev.Reach.Profile)
				}
				a.mu.Unlock()
				if !switching {
					a.syncReachGuarded(c.Reach(), false, true, startSwitchSeq, func() {
						a.switchDeferred.fellOrAnswers = true
					})
				}
				return
			}
			if a.skipSwitchJoins > 0 {
				a.skipSwitchJoins--
				a.mu.Unlock()
				if !switching {
					a.syncReachGuarded(c.Reach(), false, true, startSwitchSeq, func() {
						a.switchDeferred.fellOrAnswers = true
					})
				}
				return
			}
			if a.skipInitialJoin {
				a.skipInitialJoin = false
				a.mu.Unlock()
				if !switching {
					a.syncReachGuarded(c.Reach(), false, true, startSwitchSeq, func() {
						a.switchDeferred.fellOrAnswers = true
					})
				}
				return
			}
		}
		if switching {
			a.switchDeferred.recordEvent(ev)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()

		live := c.Reach()
		staleProfile := ev.Reach.Profile != "" && live.Profile != "" && ev.Reach.Profile != live.Profile
		if ev.Kind == icebath.EventFell || ev.Kind == icebath.EventAnswers {
			if a.syncReachGuarded(live, false, true, startSwitchSeq, func() {
				a.switchDeferred.recordEvent(ev)
			}) && ev.Text != "" && !staleProfile {
				a.Notify("info", "Connection", CleanCLIGuidance(ev.Text))
			}
			return
		}
		if staleProfile {
			a.syncReachGuarded(live, false, true, startSwitchSeq, func() {
				a.switchDeferred.fellOrAnswers = true
			})
			return
		}
		profileFallback := ev.Kind == icebath.EventProfile && !strings.Contains(ev.Text, "was renamed")
		committedSeq := startSwitchSeq
		if profileFallback {
			var ok bool
			committedSeq, ok = a.resetAndSyncProfileSwitch(live, true, startSwitchSeq, &ev)
			if !ok {
				return
			}
		} else {
			if !a.syncReachImpl(live, true, true, false, startSwitchSeq, func() {
				a.switchDeferred.recordEvent(ev)
			}, func() {
				if ev.Kind == icebath.EventProfile && live.Profile != "" {
					delete(a.skipSwitchProfiles, live.Profile)
				}
				if ev.Kind == icebath.EventJoined {
					a.lastResizeSID = ""
				}
			}) {
				return
			}
		}
		if ev.Text != "" && ev.Kind != icebath.EventJoined {
			a.Notify("info", "Connection", CleanCLIGuidance(ev.Text))
		}
		a.mu.Lock()
		if a.ctx.Err() != nil || a.profileSwitchSeq != committedSeq {
			a.mu.Unlock()
			return
		}
		if a.profileSwitching > 0 {
			a.switchDeferred.needFollowers = true
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		go a.refreshMetadata()
		chatInfoSID := a.Active.Get().ID
		if profileFallback {
			chatInfoSID = ""
		}
		go a.refreshChatInfo(chatInfoSID)
		go a.refreshSessions()
		go a.refreshProcesses()
		a.mu.Lock()
		if a.ctx.Err() != nil || a.profileSwitchSeq != committedSeq {
			a.mu.Unlock()
			return
		}
		if a.profileSwitching > 0 {
			a.switchDeferred.needFollowers = true
			a.mu.Unlock()
			return
		}
		curCli := a.client
		a.mu.Unlock()
		if curCli != nil {
			a.startSudoAsksForSeq(curCli, true, committedSeq)
			a.startMCPConnectionsForSeq(curCli, true, committedSeq)
			a.startSkillSecretsForSeq(curCli, true, committedSeq)
			a.startWidgetsForSeq(curCli, true, committedSeq)
		}
	case icebath.EventNotice, icebath.EventRefused:
		if ev.Text != "" {
			a.Notify("warning", noticeTitle("Server", ev.Text), CleanCLIGuidance(ev.Text))
		} else if ev.Err != nil {
			a.Notify("warning", "Server", CleanCLIGuidance(ErrorMessage(ev.Err)))
		}
	}
}

func (a *App) syncReach(r icebath.Reach, bumpRev bool) {
	a.syncReachImpl(r, bumpRev, false, false, 0, nil, nil)
}

func (a *App) syncReachGuarded(r icebath.Reach, bumpRev, preserveProfile bool, expectedSwitchSeq uint64, onSwitching func()) bool {
	return a.syncReachImpl(r, bumpRev, true, preserveProfile, expectedSwitchSeq, onSwitching, nil)
}

func (a *App) syncReachImpl(r icebath.Reach, bumpRev, guarded, preserveProfile bool, expectedSwitchSeq uint64, onSwitching, onCommit func()) bool {
	a.mu.Lock()
	if guarded {
		if a.profileSwitchSeq != expectedSwitchSeq {
			a.mu.Unlock()
			return false
		}
		if a.profileSwitching > 0 {
			if onSwitching != nil {
				onSwitching()
			}
			a.mu.Unlock()
			return false
		}
	}
	if onCommit != nil {
		onCommit()
	}
	if preserveProfile && a.profile != "" {
		r.Profile = a.profile
	}
	var prevCatCancel context.CancelFunc
	if bumpRev {
		a.linkRev++
		prevCatCancel = a.cancelLocalCatalogLocked()
	}
	if r.Profile != "" {
		a.profile = r.Profile
	}
	rev := a.linkRev
	profSwitchSeq := a.profileSwitchSeq
	a.linkUpdateSeq++
	useq := a.linkUpdateSeq
	a.mu.Unlock()
	if prevCatCancel != nil {
		prevCatCancel()
	}
	if bumpRev {
		a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
			a.mu.Lock()
			stale := prev.LinkRev != a.linkRev
			a.mu.Unlock()
			if !stale {
				return prev
			}
			return LocalCatalogState{}
		})
	}
	a.Link.Update(func(cur Link) Link {
		if cur.updateSeq > useq {
			return cur
		}
		cur.Phase = PhaseConnected
		cur.Error = ""
		cur.Server = r.Server
		cur.Local = r.Local
		cur.Profile = r.Profile
		cur.Fell = r.Fell
		cur.FellReason = r.Why
		cur.Answers = r.Answers
		cur.Revision = rev
		cur.ProfileSwitchSeq = profSwitchSeq
		cur.updateSeq = useq
		return cur
	})
	return true
}

func (a *App) startFollowers(c *icebath.Client) {
	go a.refreshMetadata()
	go a.refreshChatInfo(a.Active.Get().ID)

	// Readiness, config, and provider change stream for chat metadata.
	c.FollowChanges(a.ctx, &agentv1.ChangesRequest{
		Topics: []string{"readiness", "config", "providers"},
	}, func(ch *agentv1.Change) {
		if ch == nil {
			return
		}
		if prof := ch.GetProfile(); prof != "" {
			if curProf := a.Link.Get().Profile; curProf != "" && prof != curProf {
				return
			}
		}
		topic := ch.GetTopic()
		if ch.GetSequence() == 0 || topic == "readiness" || topic == "config" || topic == "providers" {
			go a.refreshChatInfo(a.Active.Get().ID)
		}
	}, icebath.FollowOptions{})

	// Sessions list stream.
	c.FollowSessions(a.ctx, func(_ *sessionsv1.WatchResponse) {
		go a.refreshSessions()
	}, icebath.FollowOptions{})
	go a.refreshSessions()

	// Ongoing live session states.
	c.FollowOngoing(a.ctx, func(live []*agentv1.LiveSession) {
		mLive := make(map[string]*agentv1.LiveSession, len(live))
		for _, ls := range live {
			if ls != nil && ls.GetSessionId() != "" {
				mLive[ls.GetSessionId()] = ls
			}
		}
		a.mu.Lock()
		a.liveSess = mLive
		a.mu.Unlock()
		a.publishSessions()
	}, icebath.FollowOptions{})

	// Background processes stream.
	c.FollowProcesses(a.ctx, &terminalv1.WatchRequest{}, func(resp *terminalv1.WatchResponse) {
		if resp == nil {
			return
		}
		go a.refreshProcesses()
	}, icebath.FollowOptions{})
	go a.refreshProcesses()

	// Setup readiness stream.
	c.FollowSetup(a.ctx, &setupv1.WatchRequest{}, func(st *setupv1.StateResponse) {
		if st == nil {
			return
		}
		a.Link.Update(func(cur Link) Link {
			cur.SetupDue = st.GetDue()
			cur.SetupSaid = CleanText(cmp.Or(st.GetAttentionStep(), st.GetCurrent()))
			return cur
		})
	}, icebath.FollowOptions{})

	// Update notice stream.
	c.FollowUpdates(a.ctx, &updatev1.WatchRequest{}, func(n icebath.UpdateNotice) {
		if n.Version != "" {
			a.Link.Update(func(cur Link) Link {
				cur.Update = n.Version
				return cur
			})
		}
	}, nil, icebath.FollowOptions{})

	// Widgets catalog stream (restartable on profile switch so SDK proto.Equal dedup never leaves Widgets nil).
	a.startWidgets(c)

	// Sessionless asks: sudo, MCP connections, skill secrets (all restartable on profile switch).
	// Browser 2FA codes require a session ID and are followed per open session in openSession.
	a.startSudoAsks(c)
	a.startMCPConnections(c)
	a.startSkillSecrets(c)
}

func (a *App) startSudoAsks(c *icebath.Client) {
	a.startSudoAsksForSeq(c, false, 0)
}

func (a *App) startSudoAsksForSeq(c *icebath.Client, checkSeq bool, expectedSwitchSeq uint64) {
	if c == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	if checkSeq && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	if a.profileSwitching > 0 {
		a.switchDeferred.needFollowers = true
		a.mu.Unlock()
		return
	}
	if a.sudoStop != nil {
		a.sudoStop()
		a.sudoStop = nil
	}
	a.sudoSeq++
	seq := a.sudoSeq
	had := len(a.sudoAsks) > 0
	if had {
		clear(a.sudoAsks)
	}
	sctx, scancel := context.WithCancel(a.ctx)
	a.sudoStop = scancel
	a.mu.Unlock()
	if had {
		a.publishAsks()
	}
	c.FollowSudo(sctx, &terminalv1.SudoAsksRequest{}, func(resp *terminalv1.SudoAsksResponse) {
		if resp == nil || sctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if a.sudoSeq != seq {
			a.mu.Unlock()
			return
		}
		if ask := resp.GetAsk(); ask != nil && ask.GetId() != "" {
			a.sudoAsks[ask.GetId()] = ask
		}
		if done := resp.GetSettled(); done != "" {
			delete(a.sudoAsks, done)
		}
		a.mu.Unlock()
		a.publishAsks()
	}, icebath.FollowOptions{})
}

func (a *App) startMCPConnections(c *icebath.Client) {
	a.startMCPConnectionsForSeq(c, false, 0)
}

func (a *App) startMCPConnectionsForSeq(c *icebath.Client, checkSeq bool, expectedSwitchSeq uint64) {
	if c == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	if checkSeq && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	if a.profileSwitching > 0 {
		a.switchDeferred.needFollowers = true
		a.mu.Unlock()
		return
	}
	if a.mcpStop != nil {
		a.mcpStop()
		a.mcpStop = nil
	}
	a.mcpSeq++
	seq := a.mcpSeq
	had := len(a.mcpOps) > 0
	if had {
		clear(a.mcpOps)
	}
	mctx, mcancel := context.WithCancel(a.ctx)
	a.mcpStop = mcancel
	a.mu.Unlock()
	if had {
		a.publishAsks()
	}
	c.FollowConnections(mctx, &mcpv1.WatchRequest{}, func(op *mcpv1.Operation, ended bool) {
		if op == nil || op.GetId() == "" || mctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if a.mcpSeq != seq {
			a.mu.Unlock()
			return
		}
		if ended || op.GetSettled() != "" {
			delete(a.mcpOps, op.GetId())
		} else {
			a.mcpOps[op.GetId()] = op
		}
		a.mu.Unlock()
		a.publishAsks()
	}, icebath.FollowOptions{})
}

func (a *App) onCodeAsk(seq uint64, ask *browserv1.CodeAsk) {
	if ask == nil || ask.GetId() == "" {
		return
	}
	a.mu.Lock()
	if a.codeSeq != seq {
		a.mu.Unlock()
		return
	}
	if ask.GetEnded() {
		delete(a.codeAsks, ask.GetId())
	} else {
		a.codeAsks[ask.GetId()] = ask
	}
	a.mu.Unlock()
	a.publishAsks()
}

func (a *App) startWidgets(c *icebath.Client) {
	a.startWidgetsForSeq(c, false, 0)
}

func (a *App) startWidgetsForSeq(c *icebath.Client, checkSeq bool, expectedSwitchSeq uint64) {
	if c == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	if checkSeq && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	if a.profileSwitching > 0 {
		a.switchDeferred.needFollowers = true
		a.mu.Unlock()
		return
	}
	if a.widgetsStop != nil {
		a.widgetsStop()
		a.widgetsStop = nil
	}
	a.widgetsCatalogSeq++
	seq := a.widgetsCatalogSeq
	wctx, wcancel := context.WithCancel(a.ctx)
	a.widgetsStop = wcancel
	a.mu.Unlock()
	go func() {
		defer wcancel()
		_ = c.FollowWidgets(wctx, icebath.ListFollow{}, func(list []*extensionsv1.Widget) {
			if wctx.Err() != nil {
				return
			}
			cloned := slices.Clone(list)
			published := false
			a.Widgets.Update(func(cur []*extensionsv1.Widget) []*extensionsv1.Widget {
				a.mu.Lock()
				current := a.widgetsCatalogSeq == seq
				a.mu.Unlock()
				if !current {
					return cur
				}
				published = true
				return cloned
			})
			if published {
				a.WidgetsRev.Update(func(v uint64) uint64 { return v + 1 })
			}
			a.pruneUnlistedWidgets(seq, cloned)
		})
	}()
}

func (a *App) startSkillSecrets(c *icebath.Client) {
	a.startSkillSecretsForSeq(c, false, 0)
}

func (a *App) startSkillSecretsForSeq(c *icebath.Client, checkSeq bool, expectedSwitchSeq uint64) {
	if c == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	if checkSeq && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	if a.profileSwitching > 0 {
		a.switchDeferred.needFollowers = true
		a.mu.Unlock()
		return
	}
	if a.secretStop != nil {
		a.secretStop()
		a.secretStop = nil
	}
	a.secretSeq++
	seq := a.secretSeq
	had := len(a.secretAsks) > 0
	if had {
		clear(a.secretAsks)
	}
	sctx, scancel := context.WithCancel(a.ctx)
	a.secretStop = scancel
	a.mu.Unlock()
	if had {
		a.publishAsks()
	}
	go func() {
		defer scancel()
		a.followSkillSecrets(sctx, c, seq)
	}()
}

const (
	skillSecretsBackoffMin = time.Second
	skillSecretsBackoffMax = 15 * time.Second
)

func isPermanentConnectError(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnimplemented,
		connect.CodePermissionDenied,
		connect.CodeUnauthenticated,
		connect.CodeFailedPrecondition,
		connect.CodeInvalidArgument:
		return true
	default:
		return false
	}
}

func (a *App) followSkillSecrets(ctx context.Context, c *icebath.Client, seq uint64) {
	svc := skillsv1connect.NewSkillsServiceClient(c.Conn())
	clearCurrent := func() {
		a.mu.Lock()
		changed := a.secretSeq == seq && len(a.secretAsks) > 0
		if changed {
			clear(a.secretAsks)
		}
		a.mu.Unlock()
		if changed {
			a.publishAsks()
		}
	}
	first := true
	backoff := skillSecretsBackoffMin
	for ctx.Err() == nil {
		if !first {
			clearCurrent()
		}
		first = false
		stream, err := svc.Secrets(ctx, &skillsv1.SecretsRequest{})
		if err != nil {
			if ctx.Err() != nil || isPermanentConnectError(err) {
				clearCurrent()
				return
			}
			if !waitCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, skillSecretsBackoffMax)
			continue
		}
		var recvErr error
		for {
			msg, rerr := stream.Receive()
			if rerr != nil {
				recvErr = rerr
				_ = stream.Close()
				break
			}
			if msg == nil {
				continue
			}
			backoff = skillSecretsBackoffMin
			a.mu.Lock()
			if a.secretSeq != seq {
				a.mu.Unlock()
				_ = stream.Close()
				return
			}
			if ask := msg.GetAsk(); ask != nil && ask.GetId() != "" {
				a.secretAsks[ask.GetId()] = ask
			}
			if done := msg.GetSettled(); done != "" {
				delete(a.secretAsks, done)
			}
			a.mu.Unlock()
			a.publishAsks()
		}
		if ctx.Err() != nil {
			return
		}
		clearCurrent()
		if isPermanentConnectError(recvErr) {
			return
		}
		if !waitCtx(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, skillSecretsBackoffMax)
	}
}

func waitCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func formatAskExpiry(exp, now time.Time) string {
	if exp.IsZero() || !exp.After(now) {
		return ""
	}
	rem := exp.Sub(now)
	switch {
	case rem < time.Minute:
		return fmt.Sprintf("Expires in %ds (at %s).", max(1, int(math.Ceil(rem.Seconds()))), exp.Local().Format("15:04:05"))
	case rem < time.Hour:
		return fmt.Sprintf("Expires in %dm (at %s).", max(1, int(math.Round(rem.Minutes()))), exp.Local().Format("15:04"))
	case rem < 24*time.Hour:
		return "Expires at " + exp.Local().Format("15:04") + "."
	default:
		return "Expires at " + exp.Local().Format("Jan 2 15:04") + "."
	}
}

func appendAskDetail(detail, extra string) string {
	if extra == "" {
		return detail
	}
	if detail == "" {
		return extra
	}
	return detail + "\n" + extra
}

func (a *App) publishAsks() {
	now := time.Now()
	a.mu.Lock()
	a.asksPublishSeq++
	seq := a.asksPublishSeq
	var out []GlobalAsk
	for _, s := range a.sudoAsks {
		if s == nil {
			continue
		}
		out = append(out, GlobalAsk{
			Key:    "sudo:" + s.GetId(),
			ID:     s.GetId(),
			Kind:   AskSudo,
			Title:  "Sudo password required",
			Detail: CleanText(s.GetCommand()),
			Secret: true,
			Again:  s.GetAgain(),
		})
	}
	for _, c := range a.codeAsks {
		if c == nil {
			continue
		}
		detail := CleanText(c.GetHint())
		if dl := c.GetDeadline(); dl > 0 && !math.IsNaN(dl) && !math.IsInf(dl, 0) && dl < 1e12 {
			sec, frac := math.Modf(dl)
			exp := time.Unix(int64(sec), int64(frac*float64(time.Second)))
			detail = appendAskDetail(detail, formatAskExpiry(exp, now))
		}
		out = append(out, GlobalAsk{
			Key:    "code:" + c.GetId(),
			ID:     c.GetId(),
			Kind:   AskBrowserCode,
			Title:  "Browser code for " + cleanOneLine(c.GetSite()),
			Detail: detail,
		})
	}
	for _, s := range a.secretAsks {
		if s == nil {
			continue
		}
		detail := CleanText(cmp.Or(s.GetPrompt(), s.GetHelp(), s.GetRequiredFor()))
		if ms := s.GetExpires(); ms > 0 {
			detail = appendAskDetail(detail, formatAskExpiry(time.UnixMilli(ms), now))
		}
		out = append(out, GlobalAsk{
			Key:         "secret:" + s.GetId(),
			ID:          s.GetId(),
			Kind:        AskSkillSecret,
			Title:       "Secret for " + cleanOneLine(s.GetSkill()) + " (" + cleanOneLine(s.GetVariable()) + ")",
			Detail:      detail,
			Secret:      true,
			SecretScope: s.GetSkill(),
		})
	}
	for _, op := range a.mcpOps {
		var names []string
		for _, t := range op.GetTargets() {
			names = append(names, cleanOneLine(t.GetName()))
		}
		out = append(out, GlobalAsk{
			Key:    "mcp:" + op.GetId(),
			ID:     op.GetId(),
			Kind:   AskMCPConnect,
			Title:  "Connect MCP: " + strings.Join(names, ", "),
			Detail: CleanText(op.GetAction()),
			MCP:    op,
		})
	}
	a.mu.Unlock()
	slices.SortFunc(out, func(x, y GlobalAsk) int { return strings.Compare(x.Key, y.Key) })
	a.Asks.Update(func(cur []GlobalAsk) []GlobalAsk {
		a.mu.Lock()
		current := a.asksPublishSeq == seq
		a.mu.Unlock()
		if !current {
			return cur
		}
		return out
	})
}

func (a *App) refreshMetadata() {
	a.refreshMetadataFor(sessionDirectory(a.Active.Get()))
}

func (a *App) refreshMetadataFor(dir string) {
	a.mu.Lock()
	c := a.client
	if c == nil || a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	a.lastSlashDir = dir
	a.slashSeq++
	seq := a.slashSeq
	switchSeq := a.profileSwitchSeq
	rollbackSeq := a.switchRollbackSeq
	linkRev := a.linkRev
	a.mu.Unlock()
	a.fetchSlashCommands(c, dir, seq, switchSeq, rollbackSeq, linkRev)
}

func (a *App) fetchSlashCommands(c *icebath.Client, dir string, seq, switchSeq, rollbackSeq, linkRev uint64) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.slashSeq != seq ||
		a.profileSwitchSeq != switchSeq || a.switchRollbackSeq != rollbackSeq || a.linkRev != linkRev {
		if a.slashSeq == seq && a.profileSwitchSeq == switchSeq && a.lastSlashDir == dir {
			a.lastSlashDir = ""
		}
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	resp, err := slashv1connect.NewSlashServiceClient(c.Conn()).List(ctx, &slashv1.ListRequest{
		Surface: icebath.KindTUI,
		Folder:  dir,
	})
	if err != nil || resp == nil {
		a.mu.Lock()
		if a.slashSeq == seq && a.profileSwitchSeq == switchSeq && a.lastSlashDir == dir {
			a.lastSlashDir = ""
		}
		a.mu.Unlock()
		return
	}
	cmds := resp.GetCommands()
	a.SlashCmds.Update(func(cur []*slashv1.Command) []*slashv1.Command {
		a.mu.Lock()
		current := a.ctx.Err() == nil && a.profileSwitching == 0 && a.slashSeq == seq &&
			a.profileSwitchSeq == switchSeq && a.switchRollbackSeq == rollbackSeq && a.linkRev == linkRev
		if !current && a.slashSeq == seq && a.profileSwitchSeq == switchSeq && a.lastSlashDir == dir {
			a.lastSlashDir = ""
		}
		a.mu.Unlock()
		if !current {
			return cur
		}
		return cmds
	})
}

func (a *App) maybeRefreshSlashForDir(gen uint64, dir string) {
	a.mu.Lock()
	c := a.client
	if c == nil || a.ctx.Err() != nil || a.profileSwitching > 0 || a.sessionGen != gen || a.lastSlashDir == dir {
		a.mu.Unlock()
		return
	}
	a.lastSlashDir = dir
	a.slashSeq++
	seq := a.slashSeq
	switchSeq := a.profileSwitchSeq
	rollbackSeq := a.switchRollbackSeq
	linkRev := a.linkRev
	a.mu.Unlock()
	go a.fetchSlashCommands(c, dir, seq, switchSeq, rollbackSeq, linkRev)
}

func (a *App) refreshChatInfo(sid string) {
	a.mu.Lock()
	c := a.client
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if c == nil || a.ctx.Err() != nil || a.profileSwitching > 0 || curID != sid {
		a.mu.Unlock()
		return
	}
	a.chatInfoSeq++
	seq := a.chatInfoSeq
	switchSeq := a.profileSwitchSeq
	rollbackSeq := a.switchRollbackSeq
	linkRev := a.linkRev
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	resp, err := agentv1connect.NewAgentServiceClient(c.Conn()).Chat(ctx, &agentv1.ChatRequest{
		SessionId: sid,
	})
	if err != nil || resp == nil {
		return
	}
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.ID != sid {
			return cur
		}
		a.mu.Lock()
		if a.ctx.Err() != nil || a.profileSwitching > 0 || a.chatInfoSeq != seq ||
			a.profileSwitchSeq != switchSeq || a.switchRollbackSeq != rollbackSeq || a.linkRev != linkRev {
			a.mu.Unlock()
			return cur
		}
		a.sessionRev++
		rev := a.sessionRev
		a.mu.Unlock()
		cur.ChatInfo = resp
		cur.Revision = max(cur.Revision+1, rev)
		return cur
	})
}

// SetIncludeArchived toggles whether archived sessions are listed in Sessions and refreshes the list.
func (a *App) SetIncludeArchived(v bool) {
	a.IncludeArchived.Set(v)
	go a.refreshSessions()
}

func (a *App) refreshProcesses() {
	a.mu.Lock()
	c := a.client
	if c == nil || a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	a.processesSeq++
	seq := a.processesSeq
	switchSeq := a.profileSwitchSeq
	rollbackSeq := a.switchRollbackSeq
	linkRev := a.linkRev
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	resp, err := terminalv1connect.NewProcessServiceClient(c.Conn()).List(ctx, &terminalv1.ListRequest{})
	if err != nil || resp == nil {
		return
	}
	procs := resp.GetProcesses()
	a.Processes.Update(func(cur []*terminalv1.Process) []*terminalv1.Process {
		a.mu.Lock()
		current := a.ctx.Err() == nil && a.profileSwitching == 0 && a.processesSeq == seq &&
			a.profileSwitchSeq == switchSeq && a.switchRollbackSeq == rollbackSeq && a.linkRev == linkRev
		a.mu.Unlock()
		if !current {
			return cur
		}
		return procs
	})
}

func (a *App) refreshSessions() {
	a.mu.Lock()
	c := a.client
	if c == nil || a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	a.sessionsSeq++
	seq := a.sessionsSeq
	switchSeq := a.profileSwitchSeq
	rollbackSeq := a.switchRollbackSeq
	linkRev := a.linkRev
	a.mu.Unlock()
	includeArchived := a.IncludeArchived.Get()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).List(ctx, &sessionsv1.ListRequest{
		Filter: &sessionsv1.Filter{
			Limit:           100,
			IncludeEmpty:    true,
			IncludeArchived: includeArchived,
			Tree:            true,
		},
	})
	if err != nil || resp == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.sessionsSeq != seq ||
		a.profileSwitchSeq != switchSeq || a.switchRollbackSeq != rollbackSeq || a.linkRev != linkRev {
		a.mu.Unlock()
		return
	}
	a.storedSess = resp.GetSessions()
	a.mu.Unlock()
	a.publishSessions()
}

func (a *App) publishSessions() {
	a.mu.Lock()
	a.sessionsPublishSeq++
	seq := a.sessionsPublishSeq
	curProf := a.profile
	stored := slices.Clone(a.storedSess)
	live := make(map[string]*agentv1.LiveSession, len(a.liveSess))
	for k, v := range a.liveSess {
		if v == nil {
			continue
		}
		if lp := v.GetProfile(); lp != "" && curProf != "" && lp != curProf {
			continue
		}
		live[k] = v
	}
	a.mu.Unlock()

	seen := make(map[string]bool, len(stored))
	storedRows := make([]SessionSummary, 0, len(stored))
	for _, s := range stored {
		if s == nil || s.GetId() == "" {
			continue
		}
		seen[s.GetId()] = true
		var upd time.Time
		if ts := s.GetUpdated(); ts != nil {
			upd = ts.AsTime()
		} else if ts := s.GetCreated(); ts != nil {
			upd = ts.AsTime()
		}
		row := SessionSummary{
			ID:       s.GetId(),
			ParentID: s.GetParentId(),
			Title:    CleanText(cmp.Or(s.GetTitle(), "Untitled session")),
			Profile:  s.GetProfile(),
			Model:    s.GetModel(),
			Provider: s.GetProvider(),
			Updated:  upd,
			Messages: s.GetMessages(),
			Pinned:   s.GetPinned(),
			Archived: s.GetArchived(),
			Depth:    s.GetDepth(),
		}
		if ls := live[s.GetId()]; ls != nil {
			row.Busy = ls.GetBusy()
			row.Waiting = ls.GetWaiting()
			row.Failed = ls.GetFailed()
			row.Activity = CleanText(ls.GetActivity())
			if ls.GetTitle() != "" {
				row.Title = CleanText(ls.GetTitle())
			}
			if ls.GetModel() != "" {
				row.Model = ls.GetModel()
			}
		}
		storedRows = append(storedRows, row)
	}
	var extra []SessionSummary
	for id, ls := range live {
		if seen[id] || ls == nil {
			continue
		}
		var upd time.Time
		if ts := ls.GetStarted(); ts != nil {
			upd = ts.AsTime()
		}
		extra = append(extra, SessionSummary{
			ID:       id,
			Title:    CleanText(cmp.Or(ls.GetTitle(), "Active session")),
			Profile:  ls.GetProfile(),
			Model:    ls.GetModel(),
			Provider: ls.GetProviderTitle(),
			Updated:  upd,
			Busy:     ls.GetBusy(),
			Waiting:  ls.GetWaiting(),
			Failed:   ls.GetFailed(),
			Activity: CleanText(ls.GetActivity()),
		})
	}
	rows := storedRows
	if len(extra) > 0 {
		slices.SortFunc(extra, func(x, y SessionSummary) int {
			if !x.Updated.Equal(y.Updated) {
				if x.Updated.After(y.Updated) {
					return -1
				}
				return 1
			}
			return strings.Compare(x.ID, y.ID)
		})
		// Preserve server tree order for stored sessions and place unseen live sessions right after pinned root trees.
		insertAt := len(storedRows)
		for i, r := range storedRows {
			if r.Depth == 0 && (!r.Pinned || r.Archived) {
				insertAt = i
				break
			}
		}
		rows = make([]SessionSummary, 0, len(storedRows)+len(extra))
		rows = append(rows, storedRows[:insertAt]...)
		rows = append(rows, extra...)
		rows = append(rows, storedRows[insertAt:]...)
	}
	a.Sessions.Update(func(cur []SessionSummary) []SessionSummary {
		a.mu.Lock()
		current := a.sessionsPublishSeq == seq
		a.mu.Unlock()
		if !current {
			return cur
		}
		return rows
	})
}

// OpenSession starts following the session with id (or clears to a new empty conversation when id is empty).
func (a *App) OpenSession(id string) {
	a.openSession(id, false, true)
}

func (a *App) openSession(id string, bumpNew, manual bool) {
	a.mu.Lock()
	a.openSessionLocked(id, bumpNew, manual)
}

// openSessionIfUnchanged atomically verifies that neither the active session,
// manual switch sequence, new-session revision, connection revision, nor rollback sequence changed
// since the caller snapshotted them before opening id.
func (a *App) openSessionIfUnchanged(id, expectedSID string, expectedSwitchSeq, expectedNewRev, expectedLinkRev, expectedRollbackSeq uint64) {
	a.mu.Lock()
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if a.ctx.Err() != nil || a.profileSwitching > 0 || curID != expectedSID || a.manualSwitchSeq != expectedSwitchSeq || a.newSessRev != expectedNewRev || a.linkRev != expectedLinkRev || a.switchRollbackSeq != expectedRollbackSeq {
		a.mu.Unlock()
		return
	}
	a.openSessionLocked(id, false, false)
}

// openBranchedIfUnchanged atomically verifies that neither the active session
// (including non-manual session starts from an empty conversation), manual
// session switches, new-session clears, connection revision, nor rollback sequence changed since
// BranchSession started before opening id.
func (a *App) openBranchedIfUnchanged(id, expectedSID string, expectedSwitchSeq, expectedNewRev, expectedLinkRev, expectedRollbackSeq uint64) bool {
	a.mu.Lock()
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if a.ctx.Err() != nil || a.profileSwitching > 0 || curID != expectedSID || a.manualSwitchSeq != expectedSwitchSeq || a.newSessRev != expectedNewRev || a.linkRev != expectedLinkRev || a.switchRollbackSeq != expectedRollbackSeq {
		a.mu.Unlock()
		return false
	}
	a.openSessionLocked(id, false, true)
	return true
}

// clearSessionIfCurrent atomically clears the active conversation only if id is
// still the currently followed session under the same connection revision and rollback sequence.
func (a *App) clearSessionIfCurrent(id string, expectedLinkRev, expectedRollbackSeq uint64) {
	a.mu.Lock()
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if a.ctx.Err() != nil || a.profileSwitching > 0 || curID != id || a.linkRev != expectedLinkRev || a.switchRollbackSeq != expectedRollbackSeq {
		a.mu.Unlock()
		return
	}
	a.openSessionLocked("", false, true)
}

// openSessionLocked expects a.mu to be held by the caller and releases it on all paths.
func (a *App) openSessionLocked(id string, bumpNew, manual bool) {
	if id != "" && (a.ctx.Err() != nil || a.profileSwitching > 0) {
		a.mu.Unlock()
		return
	}
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if !bumpNew && id != "" && curID == id {
		a.mu.Unlock()
		return
	}
	switching := id != curID
	stopVoice := manual && (switching || bumpNew) && (a.voiceConv != nil || a.voiceCancel != nil)
	if a.sessionStop != nil {
		a.sessionStop()
		a.sessionStop = nil
		a.sessionCtx = nil
		a.sessionFol = nil
	}
	if a.codeStop != nil {
		a.codeStop()
		a.codeStop = nil
	}
	a.codeSeq++
	codeSeq := a.codeSeq
	a.codeSess = id
	hadCodes := len(a.codeAsks) > 0
	if hadCodes {
		clear(a.codeAsks)
	}
	if bumpNew {
		a.newSessRev++
	}
	if manual && (switching || bumpNew) {
		a.manualSwitchSeq++
	}
	nrev := a.newSessRev
	mseq := a.manualSwitchSeq
	a.sessionGen++
	gen := a.sessionGen
	a.entriesRev++
	erev := a.entriesRev
	a.hadProgress = false
	a.cachedRisks = nil
	a.cachedRisksGen = 0
	c := a.client
	if id == "" || c == nil {
		a.sessionRev++
		rev := a.sessionRev
		a.mu.Unlock()
		if stopVoice {
			a.StopVoice()
		}
		if hadCodes {
			a.publishAsks()
		}
		linkProf := a.Link.Get().Profile
		a.Active.Update(func(cur SessionView) SessionView {
			if cur.sessionGen >= gen {
				return cur
			}
			next := SessionView{Revision: rev, EntriesRev: erev, SubagentRev: cur.SubagentRev, NewSessionRev: nrev, ManualSwitchSeq: mseq, sessionGen: gen}
			if cur.ID == "" && c != nil && (cur.ChatInfo.GetProfile() == "" || linkProf == "" || cur.ChatInfo.GetProfile() == linkProf) {
				next.ChatInfo = cur.ChatInfo
			}
			return next
		})
		if c != nil {
			go a.refreshChatInfo("")
			a.maybeRefreshSlashForDir(gen, sessionDirectory(SessionView{}))
		}
		return
	}
	sctx, cancel := context.WithCancel(a.ctx)
	a.sessionStop = cancel
	a.sessionCtx = sctx
	fol := c.FollowSession(sctx, id, icebath.SessionOptions{
		Events: func(ev icebath.SessionEvent) {
			a.publishActive(gen, ev)
		},
	})
	a.sessionFol = fol
	cctx, ccancel := context.WithCancel(sctx)
	a.codeStop = ccancel
	c.FollowCodes(cctx, &browserv1.CodesRequest{Session: id}, func(ask *browserv1.CodeAsk) {
		a.onCodeAsk(codeSeq, ask)
	}, icebath.FollowOptions{})
	a.sessionRev++
	rev := a.sessionRev
	a.mu.Unlock()
	if stopVoice {
		a.StopVoice()
	}
	if hadCodes {
		a.publishAsks()
	}
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.sessionGen >= gen {
			return cur
		}
		return SessionView{ID: id, Revision: rev, EntriesRev: erev, SubagentRev: cur.SubagentRev, NewSessionRev: nrev, ManualSwitchSeq: mseq, sessionGen: gen}
	})
	go a.refreshChatInfo(id)
}

func (a *App) publishActive(gen uint64, ev icebath.SessionEvent) {
	a.mu.Lock()
	if a.sessionGen != gen || a.sessionFol == nil {
		a.mu.Unlock()
		return
	}
	fol := a.sessionFol
	tr := fol.Transcript()
	a.sessionRev++
	rev := a.sessionRev
	entriesChanged := ev.Applied.Reset || ev.Applied.Added > 0 || len(ev.Applied.Changed) > 0 || ev.Applied.Cut > 0 || ev.Applied.Session != "" || ev.Applied.Renewed
	riskChanged := entriesChanged || ev.Event.GetToolRisk() != nil
	prevHadProgress := a.hadProgress
	var isBusyOrSnapEnd bool
	if ev.Event != nil {
		switch ev.Event.GetEvent().(type) {
		case *agentv1.WatchResponse_Busy, *agentv1.WatchResponse_SnapshotEnd:
			isBusyOrSnapEnd = true
		}
	}
	baseChanged := riskChanged || ev.Event.GetProgress() != nil || ev.Event.GetSide() != nil ||
		(prevHadProgress && (isBusyOrSnapEnd || ev.Applied.Settled))
	if baseChanged || a.cachedRisksGen != gen {
		a.entriesRev++
	}
	erev := a.entriesRev
	needRisks := riskChanged || a.cachedRisksGen != gen || a.cachedRisks == nil
	cachedRisks := a.cachedRisks
	srev := a.subagentRev
	nrev := a.newSessRev
	mseq := a.manualSwitchSeq
	id := cmp.Or(fol.Session(), ev.Session)
	var takenPrompt string
	var takenSeq uint64
	if ev.Applied.Taken != "" {
		a.takenSeq++
		takenPrompt = ev.Applied.Taken
		takenSeq = a.takenSeq
	}
	var restartCodes bool
	var codeSeq uint64
	var cctx context.Context
	var hadCodes bool
	c := a.client
	if ev.Applied.Session != "" && id != "" && id != a.codeSess && c != nil && a.sessionCtx != nil {
		if a.codeStop != nil {
			a.codeStop()
			a.codeStop = nil
		}
		a.codeSeq++
		codeSeq = a.codeSeq
		a.codeSess = id
		hadCodes = len(a.codeAsks) > 0
		if hadCodes {
			clear(a.codeAsks)
		}
		var ccancel context.CancelFunc
		cctx, ccancel = context.WithCancel(a.sessionCtx)
		a.codeStop = ccancel
		restartCodes = true
	}
	a.mu.Unlock()

	if hadCodes {
		a.publishAsks()
	}
	if restartCodes {
		c.FollowCodes(cctx, &browserv1.CodesRequest{Session: id}, func(ask *browserv1.CodeAsk) {
			a.onCodeAsk(codeSeq, ask)
		}, icebath.FollowOptions{})
	}
	if tr == nil {
		return
	}
	draftText, draftReason := tr.Draft()
	lat, rate := tr.Pace()
	entries := tr.Entries()
	risks := cachedRisks
	if needRisks {
		risks = make(map[string]*agentv1.ToolRisk)
		recordRisk := func(key string) {
			if key == "" {
				return
			}
			if _, exists := risks[key]; exists {
				return
			}
			if r := tr.Risk(key); r != nil {
				risks[key] = r
			}
		}
		for _, e := range entries {
			if e.Message == nil {
				continue
			}
			for _, tc := range e.Message.GetToolCalls() {
				recordRisk(tc.GetId())
				recordRisk(tc.GetUid())
			}
			recordRisk(e.Message.GetToolCallId())
			recordRisk(e.Message.GetToolCallUid())
		}
		a.mu.Lock()
		if a.sessionGen == gen {
			a.cachedRisks = risks
			a.cachedRisksGen = gen
		}
		a.mu.Unlock()
	}
	st := tr.State()
	attached := slices.Clone(tr.Attached().GetStaged())
	control := tr.Control()
	progress := tr.Progress()
	if hasProg := len(progress) > 0; hasProg != prevHadProgress {
		a.mu.Lock()
		if a.sessionGen == gen {
			a.hadProgress = hasProg
			if !hasProg && !baseChanged {
				a.entriesRev++
				erev = a.entriesRev
			}
		}
		a.mu.Unlock()
	}

	var applied bool
	var refreshChat bool
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.sessionGen > gen {
			return cur
		}
		applied = true
		next := SessionView{
			ID:              id,
			Title:           CleanText(tr.Title()),
			Settled:         tr.Settled(),
			Busy:            tr.Busy(),
			Activity:        CleanText(tr.Activity()),
			Latency:         lat,
			Rate:            rate,
			Entries:         entries,
			DraftText:       draftText,
			DraftReasoning:  draftReason,
			Approvals:       tr.Approvals(),
			Questions:       tr.Questions(),
			Queue:           tr.Queue(),
			State:           st,
			Todos:           tr.Todos(),
			Subagents:       tr.Subagents(),
			Sides:           tr.Sides(),
			Progress:        progress,
			Risks:           risks,
			Failure:         tr.Failure(),
			Exhausted:       tr.Exhausted(),
			SignIn:          tr.SignIn(),
			Attached:        attached,
			Control:         control,
			Revision:        rev,
			EntriesRev:      erev,
			SubagentRev:     srev,
			NewSessionRev:   nrev,
			ManualSwitchSeq: mseq,
			sessionGen:      gen,
		}
		if cur.ID == id {
			next.ChatInfo = cur.ChatInfo
			next.TakenPrompt = cur.TakenPrompt
			next.TakenSeq = cur.TakenSeq
			next.SubagentRev = max(next.SubagentRev, cur.SubagentRev)
		}
		if takenSeq != 0 {
			next.TakenPrompt = takenPrompt
			next.TakenSeq = takenSeq
		}
		if ev.Applied.Session != "" {
			refreshChat = true
		} else if ev.Event.GetState() != nil {
			prevSt := cur.State
			if prevSt.GetModel() != st.GetModel() ||
				prevSt.GetProvider() != st.GetProvider() ||
				prevSt.GetReasoningEffort() != st.GetReasoningEffort() {
				refreshChat = true
			}
		}
		return next
	})
	if !applied {
		return
	}
	if refreshChat {
		go a.refreshChatInfo(id)
	}
	if dir := st.GetDirectory(); dir != "" {
		a.maybeRefreshSlashForDir(gen, dir)
	} else if tr.Settled() {
		a.maybeRefreshSlashForDir(gen, sessionDirectory(SessionView{}))
	}
}

// NewSession opens a clean unsent conversation in the UI and signals editors to clear drafts.
func (a *App) NewSession() {
	a.openSession("", true, true)
}

// DeleteSession deletes session id on the server and clears it if currently open.
func (a *App) DeleteSession(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	c := a.client
	startLinkRev := a.linkRev
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if c == nil {
		a.Notify("error", "Delete session", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		_, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Delete(ctx, &sessionsv1.DeleteRequest{
			Id:      id,
			Profile: profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Delete session", ErrorMessage(err))
			}
			return
		}
		a.clearSessionIfCurrent(id, startLinkRev, startRollbackSeq)
		if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.refreshSessions()
		}
	}()
}

// SearchSessions searches stored session transcripts matching query and returns ranked hits.
func (a *App) SearchSessions(ctx context.Context, query string) ([]*sessionsv1.Hit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	c := a.Client()
	if c == nil {
		return nil, errors.New("not connected to an icebath server")
	}
	if ctx == nil {
		ctx = a.ctx
	}
	resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Search(ctx, &sessionsv1.SearchRequest{
		Query: query,
		Limit: 50,
	})
	if err != nil {
		return nil, err
	}
	return resp.GetHits(), nil
}

// RenameSession updates the title of session id on the server and refreshes the sessions list.
func (a *App) RenameSession(id, title string) {
	title = strings.TrimSpace(title)
	if id == "" || title == "" {
		return
	}
	c, profile, startProfileSeq, startRollbackSeq, switching := a.mutatorClient()
	if switching {
		return
	}
	if c == nil {
		a.Notify("error", "Rename session", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Rename(ctx, &sessionsv1.RenameRequest{
			Id:      id,
			Title:   title,
			Profile: profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Rename session", ErrorMessage(err))
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		shown := CleanText(cmp.Or(resp.GetTitle(), title))
		if a.Active.Get().ID == id {
			a.mu.Lock()
			if a.ctx.Err() != nil || a.profileSwitching > 0 || a.profileSwitchSeq != startProfileSeq || a.switchRollbackSeq != startRollbackSeq {
				a.mu.Unlock()
				return
			}
			a.sessionRev++
			rev := a.sessionRev
			a.mu.Unlock()
			a.Active.Update(func(cur SessionView) SessionView {
				if cur.ID != id {
					return cur
				}
				cur.Title = shown
				cur.Revision = max(cur.Revision+1, rev)
				return cur
			})
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		a.Notify("success", "Rename session", fmt.Sprintf("Renamed to %q.", shown))
		a.refreshSessions()
	}()
}

// MarkSession updates pinned and archived flags on session id and refreshes the sessions list.
func (a *App) MarkSession(id string, pinned *bool, archived *bool) {
	if id == "" || (pinned == nil && archived == nil) {
		return
	}
	c, profile, startProfileSeq, startRollbackSeq, switching := a.mutatorClient()
	if switching {
		return
	}
	if c == nil {
		a.Notify("error", "Session", "Not connected to server.")
		return
	}
	var pinCopy, archCopy *bool
	if pinned != nil {
		v := *pinned
		pinCopy = &v
	}
	if archived != nil {
		v := *archived
		archCopy = &v
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		_, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Mark(ctx, &sessionsv1.MarkRequest{
			Id:       id,
			Pinned:   pinCopy,
			Archived: archCopy,
			Profile:  profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Session", ErrorMessage(err))
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		var parts []string
		if pinCopy != nil {
			if *pinCopy {
				parts = append(parts, "Session pinned")
			} else {
				parts = append(parts, "Session unpinned")
			}
		}
		if archCopy != nil {
			if *archCopy {
				parts = append(parts, "Session archived")
			} else {
				parts = append(parts, "Session unarchived")
			}
		}
		if len(parts) > 0 {
			a.Notify("info", "Session", strings.Join(parts, ". ")+".")
		}
		a.refreshSessions()
	}()
}

// BranchSession creates a branched copy of session id on the server and opens it if returned.
func (a *App) BranchSession(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	c := a.client
	startSID := ""
	if a.sessionFol != nil {
		startSID = a.sessionFol.Session()
	}
	startSwitchSeq := a.manualSwitchSeq
	startNewRev := a.newSessRev
	startLinkRev := a.linkRev
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if c == nil {
		a.Notify("error", "Branch session", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Branch(ctx, &sessionsv1.BranchRequest{
			Id:      id,
			Profile: profile,
			Source:  icebath.KindTUI,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Branch session", ErrorMessage(err))
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		if branched := resp.GetSession(); branched != nil && branched.GetId() != "" {
			opened := a.openBranchedIfUnchanged(branched.GetId(), startSID, startSwitchSeq, startNewRev, startLinkRev, startRollbackSeq)
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			verb := "Opened"
			if !opened {
				verb = "Created"
			}
			if title := CleanText(branched.GetTitle()); title != "" {
				a.Notify("success", "Branch session", fmt.Sprintf("%s branch %q.", verb, title))
			} else {
				a.Notify("success", "Branch session", verb+" branched session.")
			}
		}
		a.refreshSessions()
	}()
}

// RemoveQueued removes a single queued message by id from the active session.
func (a *App) RemoveQueued(id string) {
	if id == "" {
		return
	}
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Queue", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).RemoveQueued(ctx, &agentv1.RemoveQueuedRequest{
			SessionId: sid,
			Id:        id,
			Profile:   profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// ClearQueue clears all queued messages on the active session.
func (a *App) ClearQueue() {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Queue", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).ClearQueue(ctx, &agentv1.ClearQueueRequest{
			SessionId: sid,
			Profile:   profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// ReleaseQueue releases held queued messages on the active session.
func (a *App) ReleaseQueue() {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Queue", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).ReleaseQueue(ctx, &agentv1.ReleaseQueueRequest{
			SessionId: sid,
			Profile:   profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// SteerQueued promotes a queued message by id to steer the running turn on the active session.
func (a *App) SteerQueued(id string) {
	if id == "" {
		return
	}
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Queue", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).SteerQueued(ctx, &agentv1.SteerQueuedRequest{
			SessionId: sid,
			Id:        id,
			Profile:   profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// DetachAttachment removes a staged attachment by id from the active session, or all staged attachments when id is empty.
func (a *App) DetachAttachment(id string) {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Attachments", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Detach(ctx, &agentv1.DetachRequest{
			SessionId: sid,
			Profile:   profile,
			Id:        id,
			All:       id == "",
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Attachments", ErrorMessage(err))
		}
	}()
}

// ResizeSession reports the terminal dimensions of the active session to the server.
func (a *App) ResizeSession(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	c := a.client
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	if c == nil || sid == "" {
		a.mu.Unlock()
		return
	}
	if a.lastResizeSID == sid && a.lastResizeCols == cols && a.lastResizeRows == rows {
		a.mu.Unlock()
		return
	}
	a.lastResizeSID = sid
	a.lastResizeCols = cols
	a.lastResizeRows = rows
	a.resizeSeq++
	reqSeq := a.resizeSeq
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	clearDedup := func() {
		a.mu.Lock()
		if a.resizeSeq == reqSeq && a.lastResizeSID == sid && a.lastResizeCols == cols && a.lastResizeRows == rows && a.profileSwitchSeq == startProfileSeq {
			a.lastResizeSID = ""
		}
		a.mu.Unlock()
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			clearDedup()
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Resize(ctx, &agentv1.ResizeRequest{
			SessionId: sid,
			Profile:   profile,
			Columns:   int32(cols),
			Rows:      int32(rows),
		}); err != nil || !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			clearDedup()
		}
	}()
}

// PauseSubagents pauses or resumes subagents running under the active session.
func (a *App) PauseSubagents(paused bool, onDone func(ok bool, actualPaused bool)) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		if onDone != nil {
			onDone(false, !paused)
		}
		return
	}
	c := a.client
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if sid == "" {
		if onDone != nil {
			onDone(false, !paused)
		}
		return
	}
	if c == nil {
		a.Notify("error", "Subagents", "Not connected to server.")
		if onDone != nil {
			onDone(false, !paused)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, !paused)
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		resp, err := agentv1connect.NewAgentServiceClient(c.Conn()).Pause(ctx, &agentv1.PauseRequest{
			SessionId: sid,
			Profile:   profile,
			Paused:    paused,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Subagents", ErrorMessage(err))
			}
			if onDone != nil {
				onDone(false, !paused)
			}
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.bumpSubagentRev(sid)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, !paused)
			}
			return
		}
		actual := paused
		if resp != nil {
			actual = resp.GetPaused()
		}
		if onDone != nil {
			onDone(true, actual)
		}
		if actual != paused && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.bumpSubagentRev(sid)
		}
	}()
}

func (a *App) bumpSubagentRev(sid string) {
	if sid == "" || a.Active.Get().ID != sid {
		return
	}
	a.mu.Lock()
	a.subagentRev++
	srev := a.subagentRev
	a.mu.Unlock()
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.ID != sid {
			return cur
		}
		cur.SubagentRev = max(cur.SubagentRev+1, srev)
		return cur
	})
}

func sessionDirectory(active SessionView) string {
	if dir := active.State.GetDirectory(); dir != "" {
		return dir
	}
	wd, _ := os.Getwd()
	return wd
}

// CompleteSlash returns slash command and argument completions for a partially typed input line.
func (a *App) CompleteSlash(ctx context.Context, line string) (*slashv1.CompleteResponse, error) {
	c := a.Client()
	if c == nil {
		return nil, errors.New("not connected to an icebath server")
	}
	if ctx == nil {
		ctx = a.ctx
	}
	active := a.Active.Get()
	return slashv1connect.NewSlashServiceClient(c.Conn()).Complete(ctx, &slashv1.CompleteRequest{
		Line:    line,
		Session: active.ID,
		Folder:  sessionDirectory(active),
		Surface: icebath.KindTUI,
	})
}

// CompleteReference returns @-reference completions for a partial reference token.
func (a *App) CompleteReference(ctx context.Context, query string) (*referencesv1.CompleteResponse, error) {
	c := a.Client()
	if c == nil {
		return nil, errors.New("not connected to an icebath server")
	}
	if ctx == nil {
		ctx = a.ctx
	}
	active := a.Active.Get()
	return referencesv1connect.NewReferencesServiceClient(c.Conn()).Complete(ctx, &referencesv1.CompleteRequest{
		SessionId: active.ID,
		Word:      query,
		Directory: sessionDirectory(active),
	})
}

// Send submits text (or a slash command starting with '/') to the active session, creating one if needed.
func (a *App) Send(text string) {
	a.sendImpl(text, false, 0)
}

// SendForSeq submits text only if the app is not mid-profile-switch and still at expectedSwitchSeq.
func (a *App) SendForSeq(expectedSwitchSeq uint64, text string) {
	a.sendImpl(text, true, expectedSwitchSeq)
}

func (a *App) sendImpl(text string, checkSeq bool, expectedSwitchSeq uint64) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || (checkSeq && a.profileSwitchSeq != expectedSwitchSeq) {
		a.mu.Unlock()
		return
	}
	c := a.client
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	startSwitchSeq := a.manualSwitchSeq
	startNewRev := a.newSessRev
	startLinkRev := a.linkRev
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if c == nil {
		a.Notify("warning", "Offline", "Not connected to an icebath server yet.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		agents := agentv1connect.NewAgentServiceClient(c.Conn())

		req := &agentv1.SendRequest{
			SessionId: sid,
			Text:      text,
			Profile:   profile,
			Surface:   icebath.KindTUI,
		}
		if sid == "" {
			wd, _ := os.Getwd()
			req.Start = &agentv1.NewSession{Directory: wd}
			if env, err := c.Environment(ctx, profile); err == nil && env != nil {
				req.ClientEnv = env.Env
				req.ClientHost = env.Host
				req.Launched = env.Launched
			}
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
		}
		resp, err := agents.Send(ctx, req)
		if err != nil {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			title := "Send"
			if strings.HasPrefix(text, "/") {
				cmd := text
				if idx := strings.IndexAny(text, " \t\r\n"); idx >= 0 {
					cmd = text[:idx]
				}
				if len(cmd) > 1 && !strings.ContainsRune(cmd[1:], '/') {
					title = cmd
				}
			}
			a.Notify("error", title, ErrorMessage(err))
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		if resp != nil {
			if nextID := resp.GetSessionId(); nextID != "" && nextID != sid {
				a.openSessionIfUnchanged(nextID, sid, startSwitchSeq, startNewRev, startLinkRev, startRollbackSeq)
			}
			if act := resp.GetUiAction(); act != nil && act.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED {
				a.mu.Lock()
				sameLink := a.ctx.Err() == nil && a.linkRev == startLinkRev && a.profileSwitching == 0 &&
					a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
				a.mu.Unlock()
				if sameLink {
					a.emitAction(startProfileSeq, startRollbackSeq, act)
				}
			}
		}
	}()
}

func (a *App) emitAction(startProfileSeq, startRollbackSeq uint64, act *slashv1.UiAction) {
	if act == nil || act.GetKind() == slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED {
		return
	}
	if act.GetKind() == slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		go func() {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			if _, err := icebath.OpenAction(a.ctx, act, nil); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Open link", ErrorMessage(err))
			}
		}()
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.profileSwitchSeq != startProfileSeq || a.switchRollbackSeq != startRollbackSeq {
		a.mu.Unlock()
		return
	}
	a.actionSeq++
	seq := a.actionSeq
	a.mu.Unlock()
	a.Actions.Update(func(cur UIAction) UIAction {
		if cur.Seq > seq {
			return cur
		}
		return UIAction{
			Seq:              seq,
			ProfileSwitchSeq: startProfileSeq,
			Kind:             act.GetKind(),
			Target:           act.GetTarget(),
			Argument:         act.GetArgument(),
			Extension:        act.GetExtension(),
		}
	})
}

// Stop cancels the running turn in the active session.
func (a *App) Stop() {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		return
	}
	if c == nil {
		a.Notify("error", "Stop", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Stop(ctx, &agentv1.StopRequest{
			SessionId: sid,
			Profile:   profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "Stop", ErrorMessage(err))
		}
	}()
}

// Approve approves a pending tool approval in the active session.
func (a *App) Approve(approvalID string, scope agentv1.ApprovalScope, onDone func(ok bool)) {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		if onDone != nil {
			onDone(false)
		}
		return
	}
	if c == nil {
		a.Notify("error", "Approve", "Not connected to server.")
		if onDone != nil {
			onDone(false)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Approve(ctx, &agentv1.ApproveRequest{
			SessionId: sid,
			Id:        approvalID,
			Scope:     scope,
			Profile:   profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Approve", ErrorMessage(err))
			}
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if onDone != nil {
			onDone(true)
		}
	}()
}

// Deny denies a pending tool approval in the active session.
func (a *App) Deny(approvalID, reason string, onDone func(ok bool)) {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		if onDone != nil {
			onDone(false)
		}
		return
	}
	if c == nil {
		a.Notify("error", "Deny", "Not connected to server.")
		if onDone != nil {
			onDone(false)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Deny(ctx, &agentv1.DenyRequest{
			SessionId: sid,
			Id:        approvalID,
			Reason:    reason,
			Profile:   profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Deny", ErrorMessage(err))
			}
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if onDone != nil {
			onDone(true)
		}
	}()
}

// AnswerQuestion answers one question in a pending question batch.
func (a *App) AnswerQuestion(batchID, questionID string, values []string, onDone func(ok bool)) {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		if onDone != nil {
			onDone(false)
		}
		return
	}
	if c == nil {
		a.Notify("error", "Answer", "Not connected to server.")
		if onDone != nil {
			onDone(false)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Answer(ctx, &agentv1.AnswerRequest{
			SessionId:  sid,
			Id:         batchID,
			QuestionId: questionID,
			Answer:     &agentv1.Answer{Values: values},
			Profile:    profile,
		})
		if err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Answer", ErrorMessage(err))
			}
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if onDone != nil {
			onDone(true)
		}
	}()
}

// DismissQuestions dismisses the active question batch.
func (a *App) DismissQuestions(batchID string, onDone func(ok bool)) {
	c, sid, profile, startProfileSeq, startRollbackSeq, switching := a.activeSessionMutator()
	if switching || sid == "" {
		if onDone != nil {
			onDone(false)
		}
		return
	}
	if c == nil {
		a.Notify("error", "Dismiss", "Not connected to server.")
		if onDone != nil {
			onDone(false)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Dismiss(ctx, &agentv1.DismissRequest{
			SessionId: sid,
			Id:        batchID,
			Profile:   profile,
		}); err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Dismiss", ErrorMessage(err))
			}
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false)
			}
			return
		}
		if onDone != nil {
			onDone(true)
		}
	}()
}

// AnswerSudo answers a pending sudo password prompt.
func (a *App) AnswerSudo(id, password string, onDone func(ok bool, errMsg string)) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		if onDone != nil {
			onDone(false, "")
		}
		return
	}
	c := a.client
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	reqProfile := cmp.Or(a.sudoAsks[id].GetProfile(), a.profile)
	a.mu.Unlock()
	if c == nil {
		msg := "Not connected to server."
		if onDone != nil {
			onDone(false, msg)
		} else {
			a.Notify("error", "Sudo", msg)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		resp, err := terminalv1connect.NewSudoServiceClient(c.Conn()).Answer(ctx, &terminalv1.AnswerSudoRequest{
			Id:       id,
			Password: password,
			Profile:  reqProfile,
		})
		if err != nil {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			msg := CleanCLIGuidance(ErrorMessage(err))
			if msg == "" {
				msg = "Request failed."
			}
			if onDone != nil {
				onDone(false, msg)
			} else {
				a.Notify("error", "Sudo", msg)
			}
			return
		}
		if resp.GetGone() {
			a.mu.Lock()
			stable := a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
			existed := false
			if stable {
				_, existed = a.sudoAsks[id]
				if existed {
					delete(a.sudoAsks, id)
				}
			}
			a.mu.Unlock()
			if !stable {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			if existed {
				a.publishAsks()
			}
		} else if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		if onDone != nil {
			onDone(true, "")
		}
	}()
}

// AnswerBrowserCode answers a pending browser verification code prompt.
func (a *App) AnswerBrowserCode(id, code string, onDone func(ok bool, errMsg string)) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		if onDone != nil {
			onDone(false, "")
		}
		return
	}
	c := a.client
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	reqProfile := cmp.Or(a.codeAsks[id].GetProfile(), a.profile)
	a.mu.Unlock()
	if c == nil {
		msg := "Not connected to server."
		if onDone != nil {
			onDone(false, msg)
		} else {
			a.Notify("error", "Browser code", msg)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		resp, err := browserv1connect.NewBrowserServiceClient(c.Conn()).Code(ctx, &browserv1.CodeRequest{
			Id:      id,
			Code:    code,
			Profile: reqProfile,
		})
		if err != nil {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			msg := CleanCLIGuidance(ErrorMessage(err))
			if msg == "" {
				msg = "Request failed."
			}
			if onDone != nil {
				onDone(false, msg)
			} else {
				a.Notify("error", "Browser code", msg)
			}
			return
		}
		if !resp.GetAccepted() {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			msg := "Verification code was not accepted."
			if onDone != nil {
				onDone(false, msg)
			} else {
				a.Notify("warning", "Browser code", msg)
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		if onDone != nil {
			onDone(true, "")
		}
	}()
}

// DismissBrowserCode removes a dismissed browser verification code prompt from the local ask queue.
func (a *App) DismissBrowserCode(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	_, existed := a.codeAsks[id]
	if existed {
		delete(a.codeAsks, id)
	}
	a.mu.Unlock()
	if existed {
		a.publishAsks()
	}
}

// AnswerSkillSecret answers a pending skill secret prompt.
func (a *App) AnswerSkillSecret(id, value string, onDone func(ok bool, errMsg string)) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		if onDone != nil {
			onDone(false, "")
		}
		return
	}
	c := a.client
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	reqProfile := cmp.Or(a.secretAsks[id].GetProfile(), a.profile)
	a.mu.Unlock()
	if c == nil {
		msg := "Not connected to server."
		if onDone != nil {
			onDone(false, msg)
		} else {
			a.Notify("error", "Skill secret", msg)
		}
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		req := &skillsv1.AnswerSecretRequest{
			Id:    id,
			Value: value,
		}
		if reqProfile != "" {
			req.Scope = &skillsv1.Scope{Profile: reqProfile}
		}
		resp, err := skillsv1connect.NewSkillsServiceClient(c.Conn()).AnswerSecret(ctx, req)
		if err != nil {
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			msg := CleanCLIGuidance(ErrorMessage(err))
			if msg == "" {
				msg = "Request failed."
			}
			if onDone != nil {
				onDone(false, msg)
			} else {
				a.Notify("error", "Skill secret", msg)
			}
			return
		}
		if resp.GetGone() {
			a.mu.Lock()
			stable := a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
			existed := false
			if stable {
				_, existed = a.secretAsks[id]
				if existed {
					delete(a.secretAsks, id)
				}
			}
			a.mu.Unlock()
			if !stable {
				if onDone != nil {
					onDone(false, "")
				}
				return
			}
			if existed {
				a.publishAsks()
			}
		} else if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			if onDone != nil {
				onDone(false, "")
			}
			return
		}
		if onDone != nil {
			onDone(true, "")
		}
	}()
}

// RespondMCP approves or skips all targets in a pending MCP connection operation.
func (a *App) RespondMCP(op *mcpv1.Operation, connectAll bool) {
	if op == nil {
		return
	}
	c, profile, startProfileSeq, startRollbackSeq, switching := a.mutatorClient()
	if switching {
		return
	}
	if c == nil {
		a.Notify("error", "MCP", "Not connected to server.")
		return
	}
	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		answers := make([]*mcpv1.TargetAnswer, 0, len(op.GetTargets()))
		status := "skipped"
		if connectAll {
			status = "approved"
		}
		for _, t := range op.GetTargets() {
			answers = append(answers, &mcpv1.TargetAnswer{Name: t.GetName(), Status: status})
		}
		if _, err := mcpv1connect.NewMcpServiceClient(c.Conn()).Respond(ctx, &mcpv1.RespondRequest{
			Id:      op.GetId(),
			Answers: answers,
			Settle:  true,
			Profile: profile,
		}); err != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.Notify("error", "MCP", ErrorMessage(err))
		}
	}()
}

// SetModel switches the model on the active session (or profile default if none open).
func (a *App) SetModel(provider, model string) {
	a.SetModelConfirmed(provider, model, "")
}

// SetModelConfirmed switches the model on the active session (or profile default if none open),
// carrying an optional safeguard confirmation token from ProviderService.Guard.
func (a *App) SetModelConfirmed(provider, model, token string) {
	a.setModelImpl(false, 0, "", provider, model, token)
}

// SetModelFor switches the model only if the app is still at expectedSwitchSeq and expectedSID,
// preventing a session-scoped change from silently escalating into a profile-default SetPrimary.
func (a *App) SetModelFor(expectedSwitchSeq uint64, expectedSID, provider, model, token string) {
	a.setModelImpl(true, expectedSwitchSeq, expectedSID, provider, model, token)
}

func (a *App) setModelImpl(checkScope bool, expectedSwitchSeq uint64, expectedSID, provider, model, token string) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	if checkScope && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	c := a.client
	sctx := a.sessionCtx
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	if checkScope && sid != expectedSID {
		a.mu.Unlock()
		return
	}
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if c == nil {
		a.Notify("error", "Model", "Not connected to server.")
		return
	}
	go func() {
		if !a.checkSessionProfileScope(startProfileSeq, startRollbackSeq, sid) {
			return
		}
		if sid == "" {
			ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
			defer cancel()
			res, err := providerv1connect.NewProviderServiceClient(c.Conn()).SetPrimary(ctx, &providerv1.SetPrimaryRequest{
				Provider: provider,
				Model:    model,
				Token:    token,
				Profile:  profile,
			})
			if err != nil {
				if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
					a.Notify("error", "Model", CleanCLIGuidance(ErrorMessage(err)))
				}
				return
			}
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			msg := CleanCLIGuidance(res.GetSaid())
			if msg == "" {
				if provider != "" {
					msg = fmt.Sprintf("Default model set to %s (%s).", model, provider)
				} else {
					msg = fmt.Sprintf("Default model set to %s.", model)
				}
			}
			a.Notify("success", "Model", msg)
			a.refreshChatInfo("")
			return
		}
		// Interactive session model switching may wait for an in-chat safeguard approval prompt,
		// so bind its lifecycle to the active session context rather than a short RPC timeout.
		reqCtx := sctx
		if reqCtx == nil {
			reqCtx = a.ctx
		}
		res, err := agentv1connect.NewAgentServiceClient(c.Conn()).SetModel(reqCtx, &agentv1.SetModelRequest{
			SessionId: sid,
			Provider:  provider,
			Model:     model,
			Profile:   profile,
			Confirm:   token,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled || reqCtx.Err() != nil {
				return
			}
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Model", CleanCLIGuidance(ErrorMessage(err)))
			}
			return
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}
		msg := CleanCLIGuidance(res.GetSaid())
		if msg == "" {
			if provider != "" {
				msg = fmt.Sprintf("Switched to %s (%s).", model, provider)
			} else {
				msg = fmt.Sprintf("Switched to %s.", model)
			}
		}
		a.Notify("success", "Model", msg)
		a.refreshChatInfo(sid)
	}()
}

// SetEffort updates reasoning effort on the active session (or profile default if none open).
func (a *App) SetEffort(effort string) {
	a.setEffortImpl(false, 0, "", effort)
}

// SetEffortFor updates reasoning effort only if the app is still at expectedSwitchSeq and expectedSID,
// preventing a session-scoped change from silently escalating into a profile-default ConfigService.Set.
func (a *App) SetEffortFor(expectedSwitchSeq uint64, expectedSID, effort string) {
	a.setEffortImpl(true, expectedSwitchSeq, expectedSID, effort)
}

func (a *App) setEffortImpl(checkScope bool, expectedSwitchSeq uint64, expectedSID, effort string) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 {
		a.mu.Unlock()
		return
	}
	if checkScope && a.profileSwitchSeq != expectedSwitchSeq {
		a.mu.Unlock()
		return
	}
	c := a.client
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	if checkScope && sid != expectedSID {
		a.mu.Unlock()
		return
	}
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()
	if c == nil {
		a.Notify("error", "Effort", "Not connected to server.")
		return
	}
	trimmed := strings.TrimSpace(effort)
	go func() {
		if !a.checkSessionProfileScope(startProfileSeq, startRollbackSeq, sid) {
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if sid == "" {
			cfgSvc := configv1connect.NewConfigServiceClient(c.Conn())
			encoded := icebath.ResetValue
			if trimmed != "" {
				var err error
				encoded, err = icebath.EncodeValue(trimmed)
				if err != nil {
					if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
						a.Notify("error", "Effort", CleanCLIGuidance(ErrorMessage(err)))
					}
					return
				}
			}
			res, err := cfgSvc.Set(ctx, &configv1.SetRequest{
				Key:     "agent.reasoning_effort",
				Value:   encoded,
				Profile: profile,
			})
			if err != nil {
				if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
					a.Notify("error", "Effort", CleanCLIGuidance(ErrorMessage(err)))
				}
				return
			}
			if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			if note := CleanCLIGuidance(res.GetNote()); note != "" {
				a.Notify("info", "Effort", note)
			}
			a.refreshChatInfo("")
			return
		}
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).SetEffort(ctx, &agentv1.SetEffortRequest{
			SessionId: sid,
			Effort:    trimmed,
			Clear:     trimmed == "",
			Profile:   profile,
		}); err != nil {
			if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				a.Notify("error", "Effort", CleanCLIGuidance(ErrorMessage(err)))
			}
			return
		}
		if a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			a.refreshChatInfo(sid)
		}
	}()
}

// resetAndSyncProfileSwitch atomically guards, tears down active streams/voice/wake/widgets,
// clears per-profile stores, and publishes the new Link reach under a single a.mu reservation.
func (a *App) resetAndSyncProfileSwitch(r icebath.Reach, guarded bool, expectedSwitchSeq uint64, deferEv *icebath.Event) (uint64, bool) {
	a.mu.Lock()
	if guarded {
		if a.profileSwitchSeq != expectedSwitchSeq {
			a.mu.Unlock()
			return 0, false
		}
		if a.profileSwitching > 0 {
			if deferEv != nil {
				a.switchDeferred.recordEvent(*deferEv)
			}
			a.mu.Unlock()
			return 0, false
		}
		if r.Profile != "" {
			delete(a.skipSwitchProfiles, r.Profile)
		}
	}
	voiceConv := a.voiceConv
	voiceCancel := a.voiceCancel
	a.voiceConv = nil
	a.voiceCancel = nil
	a.voiceSeq++
	voiceStopSeq := a.voiceSeq

	wakeCancel := a.wakeInstallCancel
	a.wakeInstallCancel = nil
	a.wakeInstallSeq++
	wakeStopSeq := a.wakeInstallSeq

	var oldWidgets []*ActiveWidget
	if len(a.widgets) > 0 {
		oldWidgets = make([]*ActiveWidget, 0, len(a.widgets))
		for k, w := range a.widgets {
			oldWidgets = append(oldWidgets, w)
			delete(a.widgets, k)
		}
	}

	if a.sessionStop != nil {
		a.sessionStop()
		a.sessionStop = nil
	}
	a.sessionCtx = nil
	a.sessionFol = nil
	if a.codeStop != nil {
		a.codeStop()
		a.codeStop = nil
	}
	a.codeSeq++
	a.codeSess = ""
	hadCodes := len(a.codeAsks) > 0
	if hadCodes {
		clear(a.codeAsks)
	}
	if a.sudoStop != nil {
		a.sudoStop()
		a.sudoStop = nil
	}
	a.sudoSeq++
	hadSudo := len(a.sudoAsks) > 0
	if hadSudo {
		clear(a.sudoAsks)
	}
	if a.mcpStop != nil {
		a.mcpStop()
		a.mcpStop = nil
	}
	a.mcpSeq++
	hadMCP := len(a.mcpOps) > 0
	if hadMCP {
		clear(a.mcpOps)
	}
	if a.secretStop != nil {
		a.secretStop()
		a.secretStop = nil
	}
	a.secretSeq++
	hadSecrets := len(a.secretAsks) > 0
	if hadSecrets {
		clear(a.secretAsks)
	}
	if a.widgetsStop != nil {
		a.widgetsStop()
		a.widgetsStop = nil
	}

	a.profileSwitchSeq++
	profSwitchSeq := a.profileSwitchSeq
	if r.Profile != "" {
		a.profile = r.Profile
	}
	a.linkRev++
	rev := a.linkRev
	prevCatCancel := a.cancelLocalCatalogLocked()
	a.linkUpdateSeq++
	useq := a.linkUpdateSeq

	a.sessionGen++
	gen := a.sessionGen
	a.entriesRev++
	erev := a.entriesRev
	a.sessionRev++
	srev := a.sessionRev
	a.newSessRev++
	nrev := a.newSessRev
	a.manualSwitchSeq++
	mseq := a.manualSwitchSeq
	a.processesSeq++
	pseq := a.processesSeq
	a.slashSeq++
	sseq := a.slashSeq
	a.widgetsCatalogSeq++
	wseq := a.widgetsCatalogSeq
	a.sessionsSeq++
	a.chatInfoSeq++
	a.lastSlashDir = ""
	a.hadProgress = false
	a.cachedRisks = nil
	a.cachedRisksGen = 0
	a.lastResizeSID = ""
	a.storedSess = nil
	for id, ls := range a.liveSess {
		if r.Profile == "" || ls == nil || ls.GetProfile() != r.Profile {
			delete(a.liveSess, id)
		}
	}
	a.mu.Unlock()

	a.setVoiceState(voiceStopSeq, VoiceState{seq: voiceStopSeq})
	if voiceConv != nil {
		go func() {
			_ = voiceConv.Close()
			if voiceCancel != nil {
				voiceCancel()
			}
		}()
	} else if voiceCancel != nil {
		voiceCancel()
	}
	if wakeCancel != nil {
		wakeCancel()
	}
	a.setWakeInstall(wakeStopSeq, WakeInstallState{})
	if len(oldWidgets) > 0 {
		for _, w := range oldWidgets {
			if w.Cancel != nil {
				w.Cancel()
			}
			if w.Run != nil {
				w.Run.Close()
			}
		}
		a.publishOpenWidgets()
	}
	if prevCatCancel != nil {
		prevCatCancel()
	}

	if hadCodes || hadSecrets || hadSudo || hadMCP {
		a.publishAsks()
	}
	a.publishSessions()
	a.Processes.Update(func(cur []*terminalv1.Process) []*terminalv1.Process {
		a.mu.Lock()
		current := a.processesSeq == pseq && a.linkRev == rev
		a.mu.Unlock()
		if !current {
			return cur
		}
		return nil
	})
	a.SlashCmds.Update(func(cur []*slashv1.Command) []*slashv1.Command {
		a.mu.Lock()
		current := a.slashSeq == sseq && a.linkRev == rev
		a.mu.Unlock()
		if !current {
			return cur
		}
		return nil
	})
	a.Widgets.Update(func(cur []*extensionsv1.Widget) []*extensionsv1.Widget {
		a.mu.Lock()
		current := a.widgetsCatalogSeq == wseq && a.linkRev == rev
		a.mu.Unlock()
		if !current {
			return cur
		}
		return nil
	})
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.sessionGen >= gen {
			return cur
		}
		return SessionView{
			Revision:        srev,
			EntriesRev:      erev,
			SubagentRev:     cur.SubagentRev,
			NewSessionRev:   nrev,
			ManualSwitchSeq: mseq,
			sessionGen:      gen,
		}
	})
	a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
		a.mu.Lock()
		stale := prev.LinkRev != a.linkRev
		a.mu.Unlock()
		if !stale {
			return prev
		}
		return LocalCatalogState{}
	})
	a.Link.Update(func(cur Link) Link {
		if cur.updateSeq > useq {
			return cur
		}
		cur.Phase = PhaseConnected
		cur.Error = ""
		cur.Server = r.Server
		cur.Local = r.Local
		cur.Profile = r.Profile
		cur.Fell = r.Fell
		cur.FellReason = r.Why
		cur.Answers = r.Answers
		cur.Revision = rev
		cur.ProfileSwitchSeq = profSwitchSeq
		cur.updateSeq = useq
		return cur
	})
	return profSwitchSeq, true
}

// SwitchProfile switches the window's active profile via the root icebath SDK.
func (a *App) SwitchProfile(profile string) {
	if profile == "" {
		return
	}
	if a.Client() == nil {
		a.Notify("error", "Profile", "Not connected to server.")
		return
	}
	go func() {
		a.switchMu.Lock()
		defer a.switchMu.Unlock()

		c := a.Client()
		if c == nil {
			a.Notify("error", "Profile", "Not connected to server.")
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		a.mu.Lock()
		a.profileSwitching++
		a.switchDeferred = deferredSwitchEvents{}
		a.mu.Unlock()

		err := c.Switch(ctx, profile)

		if err != nil {
			// Keep profileSwitching active across any deferred fallback cleanup and syncReach
			// so a concurrent EventJoined cannot publish the fallback profile before ProfileSwitchSeq bumps.
			a.mu.Lock()
			baseProfile := a.profile
			a.mu.Unlock()

			needRefresh := false
			ranFallback := false
			lastResetProfile := ""
			sawAnyJoin := false
			synced := false
			var rollbackSeq uint64
			var committedSeq uint64
			var lastSynced icebath.Reach
			var notices []string

			for {
				live := c.Reach()
				a.mu.Lock()
				def := a.switchDeferred
				a.switchDeferred = deferredSwitchEvents{}
				nonProfileMoved := synced && (live.Server != lastSynced.Server || live.Local != lastSynced.Local)
				nonProfileChanged := synced && (nonProfileMoved || live.Fell != lastSynced.Fell || live.Why != lastSynced.Why || live.Answers != lastSynced.Answers)
				hasWork := def.hasAny() || nonProfileChanged
				if !hasWork {
					a.profileSwitching--
					committedSeq = a.profileSwitchSeq
					var unpinnedCatCancel context.CancelFunc
					var unpinnedCatSeq, unpinnedCatLinkRev uint64
					var unpinnedCatProfile string
					var unpinnedCatLoading bool
					if a.profileSwitching == 0 {
						a.switchRollbackSeq++
						rollbackSeq = a.switchRollbackSeq
						a.lastResizeSID = ""
						if !ranFallback && a.localCat.reqProfile == "" && a.localCat.cancel != nil {
							unpinnedCatProfile = a.localCat.profile
							unpinnedCatLinkRev = a.localCat.linkRev
							unpinnedCatLoading = a.localCat.loading
							unpinnedCatCancel = a.cancelLocalCatalogLocked()
							unpinnedCatSeq = a.localCat.seq
						}
					}
					a.mu.Unlock()
					if unpinnedCatCancel != nil {
						unpinnedCatCancel()
						if unpinnedCatLoading {
							a.LocalCatalog.Update(func(prev LocalCatalogState) LocalCatalogState {
								a.mu.Lock()
								same := a.localCat.seq == unpinnedCatSeq && a.linkRev == unpinnedCatLinkRev
								a.mu.Unlock()
								if !same || !prev.Loading || prev.Profile != unpinnedCatProfile || prev.LinkRev != unpinnedCatLinkRev {
									return prev
								}
								prev.Loading = false
								return prev
							})
						}
					}
					if rollbackSeq != 0 {
						a.Link.Update(func(cur Link) Link {
							if cur.SwitchRollbackSeq < rollbackSeq {
								cur.SwitchRollbackSeq = rollbackSeq
							}
							return cur
						})
					}
					break
				}
				a.mu.Unlock()

				if def.needFollowers {
					needRefresh = true
				}
				if def.hasAnyJoin() {
					sawAnyJoin = true
				}
				staleProfile := def.profileEvProf != "" && live.Profile != "" && def.profileEvProf != live.Profile

				if def.profileSeen && !staleProfile {
					if def.profileFallback && (live.Profile == "" || live.Profile != lastResetProfile) {
						a.resetAndSyncProfileSwitch(live, false, 0, nil)
						ranFallback = true
						lastResetProfile = live.Profile
					} else {
						a.syncReach(live, true)
					}
					lastSynced = live
					if live.Profile != "" {
						baseProfile = live.Profile
					}
					synced = true
					needRefresh = true
					if def.profileText != "" {
						notices = append(notices, def.profileText)
					}
					if def.reachNotice != "" && (def.reachNoticeProf == "" || live.Profile == "" || def.reachNoticeProf == live.Profile) {
						notices = append(notices, def.reachNotice)
					}
				} else if def.hasAnyJoin() || nonProfileMoved {
					snap := live
					if baseProfile != "" && snap.Profile != baseProfile {
						snap.Profile = baseProfile
					}
					if !ranFallback || !synced || nonProfileMoved {
						a.mu.Lock()
						a.lastResizeSID = ""
						a.mu.Unlock()
						a.syncReach(snap, true)
						lastSynced = snap
						if snap.Profile != "" {
							baseProfile = snap.Profile
						}
						synced = true
						needRefresh = true
					} else if nonProfileChanged || def.fellOrAnswers {
						a.syncReach(snap, false)
						lastSynced = snap
						if snap.Profile != "" {
							baseProfile = snap.Profile
						}
					}
					if def.reachNotice != "" && (def.reachNoticeProf == "" || snap.Profile == "" || def.reachNoticeProf == snap.Profile) {
						notices = append(notices, def.reachNotice)
					}
				} else if def.fellOrAnswers || def.profileSeen || nonProfileChanged {
					snap := live
					if baseProfile != "" && snap.Profile != baseProfile {
						snap.Profile = baseProfile
					}
					a.syncReach(snap, false)
					lastSynced = snap
					if snap.Profile != "" {
						baseProfile = snap.Profile
					}
					synced = true
					if def.reachNotice != "" && (def.reachNoticeProf == "" || snap.Profile == "" || def.reachNoticeProf == snap.Profile) {
						notices = append(notices, def.reachNotice)
					}
				}
			}

			if sawAnyJoin {
				a.mu.Lock()
				a.lastResizeSID = ""
				a.mu.Unlock()
			}
			for _, msg := range notices {
				a.Notify("info", "Connection", CleanCLIGuidance(msg))
			}
			if needRefresh {
				go a.refreshMetadata()
				chatInfoSID := a.Active.Get().ID
				if ranFallback {
					chatInfoSID = ""
				}
				go a.refreshChatInfo(chatInfoSID)
				go a.refreshSessions()
				go a.refreshProcesses()
				a.startSudoAsksForSeq(c, true, committedSeq)
				a.startMCPConnectionsForSeq(c, true, committedSeq)
				a.startSkillSecretsForSeq(c, true, committedSeq)
				a.startWidgetsForSeq(c, true, committedSeq)
			} else if !ranFallback && rollbackSeq != 0 {
				go a.refreshMetadata()
				go a.refreshChatInfo(a.Active.Get().ID)
				go a.refreshSessions()
				go a.refreshProcesses()
			}
			a.Notify("error", "Profile", CleanCLIGuidance(ErrorMessage(err)))
			return
		}

		// Keep profileSwitching active across cleanup, syncReach, and any secondary fallback
		// so a concurrent EventJoined/EventFell cannot publish a new profile before ProfileSwitchSeq bumps.
		live := c.Reach()
		preMoved := (live.Local || live.Server == "") && live.Profile != "" && live.Profile != profile
		a.resetAndSyncProfileSwitch(live, false, 0, nil)
		lastSynced := live
		lastResetProfile := live.Profile
		origSkipProf := live.Profile
		if origSkipProf == "" {
			origSkipProf = profile
		}
		matchedSwitchJoin := false
		sawProfileEvent := false
		var committedSeq uint64
		var notices []string

		for {
			after := c.Reach()
			a.mu.Lock()
			def := a.switchDeferred
			a.switchDeferred = deferredSwitchEvents{}
			if def.profileSeen {
				sawProfileEvent = true
			}
			if def.hasJoinFor(origSkipProf, profile) || (origSkipProf == "" && def.joinedBlank > 0) {
				matchedSwitchJoin = true
			}
			nonProfileMoved := after.Server != lastSynced.Server || after.Local != lastSynced.Local
			nonProfileChanged := nonProfileMoved || after.Fell != lastSynced.Fell || after.Why != lastSynced.Why || after.Answers != lastSynced.Answers
			hasChanges := def.profileSeen || def.fellOrAnswers || nonProfileChanged
			if !hasChanges {
				profileMoved := lastSynced.Profile != "" && origSkipProf != "" && lastSynced.Profile != origSkipProf
				if !matchedSwitchJoin && !profileMoved && !preMoved && !sawProfileEvent {
					if origSkipProf != "" {
						if a.skipSwitchProfiles == nil {
							a.skipSwitchProfiles = make(map[string]int)
						}
						a.skipSwitchProfiles[origSkipProf]++
					} else {
						a.skipSwitchJoins++
					}
				}
				a.profileSwitching--
				committedSeq = a.profileSwitchSeq
				var rollbackSeq uint64
				if a.profileSwitching == 0 {
					a.switchRollbackSeq++
					rollbackSeq = a.switchRollbackSeq
					a.lastResizeSID = ""
				}
				a.mu.Unlock()
				if rollbackSeq != 0 {
					a.Link.Update(func(cur Link) Link {
						if cur.SwitchRollbackSeq < rollbackSeq {
							cur.SwitchRollbackSeq = rollbackSeq
						}
						return cur
					})
				}
				break
			}
			a.mu.Unlock()

			afterProfileMatch := def.profileEvProf == "" || after.Profile == "" || def.profileEvProf == after.Profile
			if def.profileSeen && afterProfileMatch {
				if def.profileFallback && after.Profile != "" && after.Profile != lastResetProfile {
					a.resetAndSyncProfileSwitch(after, false, 0, nil)
					lastResetProfile = after.Profile
					lastSynced = after
				} else if after.Profile != lastSynced.Profile || nonProfileMoved {
					a.mu.Lock()
					a.lastResizeSID = ""
					a.mu.Unlock()
					a.syncReach(after, true)
					lastSynced = after
				} else if def.fellOrAnswers || nonProfileChanged {
					a.syncReach(after, false)
					lastSynced = after
				}
				if def.profileText != "" {
					notices = append(notices, def.profileText)
				}
				if def.reachNotice != "" && (def.reachNoticeProf == "" || after.Profile == "" || def.reachNoticeProf == after.Profile) {
					notices = append(notices, def.reachNotice)
				}
			} else if nonProfileMoved {
				snap := after
				if snap.Profile != lastSynced.Profile {
					snap.Profile = lastSynced.Profile
				}
				a.mu.Lock()
				a.lastResizeSID = ""
				a.mu.Unlock()
				a.syncReach(snap, true)
				lastSynced = snap
				if def.reachNotice != "" && (def.reachNoticeProf == "" || snap.Profile == "" || def.reachNoticeProf == snap.Profile) {
					notices = append(notices, def.reachNotice)
				}
			} else if def.fellOrAnswers || nonProfileChanged {
				snap := after
				if snap.Profile != lastSynced.Profile {
					snap.Profile = lastSynced.Profile
				}
				a.syncReach(snap, false)
				lastSynced = snap
				if def.reachNotice != "" && (def.reachNoticeProf == "" || snap.Profile == "" || def.reachNoticeProf == snap.Profile) {
					notices = append(notices, def.reachNotice)
				}
			}
		}

		actual := cmp.Or(lastSynced.Profile, profile)
		if actual == profile || len(notices) == 0 {
			a.Notify("success", "Profile", "Switched to "+actual+".")
		}
		for _, msg := range notices {
			a.Notify("info", "Connection", CleanCLIGuidance(msg))
		}
		go a.refreshMetadata()
		go a.refreshChatInfo("")
		go a.refreshProcesses()
		a.startSudoAsksForSeq(c, true, committedSeq)
		a.startMCPConnectionsForSeq(c, true, committedSeq)
		a.startSkillSecretsForSeq(c, true, committedSeq)
		a.startWidgetsForSeq(c, true, committedSeq)
		a.refreshSessions()
	}()
}

func (a *App) setWakeInstall(seq uint64, next WakeInstallState) {
	a.WakeInstall.Update(func(cur WakeInstallState) WakeInstallState {
		a.mu.Lock()
		current := a.wakeInstallSeq == seq
		a.mu.Unlock()
		if !current {
			return cur
		}
		return next
	})
}

// StartWakeInstall runs SpeechService.InstallEngine on the app lifecycle context so switching views
// preserves live progress, avoids leaking the stream, and blocks duplicate installs.
func (a *App) StartWakeInstall(engine string, onDone func()) {
	a.mu.Lock()
	c := a.client
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.wakeInstallCancel != nil {
		a.mu.Unlock()
		return
	}
	if c == nil {
		a.mu.Unlock()
		a.Notify("error", cmp.Or(CleanText(engine), "Wake Word"), "Not connected to server.")
		return
	}
	wctx, wcancel := context.WithTimeout(a.ctx, 10*time.Minute)
	a.wakeInstallSeq++
	seq := a.wakeInstallSeq
	a.wakeInstallCancel = wcancel
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	a.mu.Unlock()

	if profile == "" {
		profile = a.Link.Get().Profile
	}
	label := cmp.Or(CleanText(engine), "wake-word engine")
	title := cmp.Or(CleanText(engine), "Wake Word")
	a.setWakeInstall(seq, WakeInstallState{
		Active: true,
		Engine: engine,
		Step:   "Installing " + label + "...",
	})

	go func() {
		clearActive := func() bool {
			wcancel()
			a.mu.Lock()
			current := a.wakeInstallSeq == seq
			var clearSeq uint64
			if current {
				a.wakeInstallCancel = nil
				a.wakeInstallSeq++
				clearSeq = a.wakeInstallSeq
			}
			a.mu.Unlock()
			if current {
				a.setWakeInstall(clearSeq, WakeInstallState{})
			}
			return current
		}
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			clearActive()
			return
		}

		sSvc := speechv1connect.NewSpeechServiceClient(c.Conn())
		stream, err := sSvc.InstallEngine(wctx, &speechv1.InstallEngineRequest{
			Profile: profile,
			Engine:  engine,
			Session: sid,
			Surface: icebath.KindTUI,
		})
		if err != nil {
			wErr := wctx.Err()
			current := clearActive()
			if !current || !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				return
			}
			canceled := errors.Is(err, context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled || errors.Is(wErr, context.Canceled)
			if !canceled {
				a.Notify("error", title, cleanWakeInstallError(ErrorMessage(err)))
			}
			if onDone != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
				onDone()
			}
			return
		}

		var (
			gotDone    bool
			declinedBy string
			errMsg     string
			streamErr  error
		)
		for {
			ev, recvErr := stream.Receive()
			if recvErr != nil {
				if !errors.Is(recvErr, io.EOF) {
					streamErr = recvErr
				}
				break
			}
			if ev == nil {
				continue
			}
			switch e := ev.GetEvent().(type) {
			case *speechv1.InstallEngineEvent_Step:
				if step := CleanText(e.Step); step != "" {
					a.setWakeInstall(seq, WakeInstallState{
						Active: true,
						Engine: engine,
						Step:   step,
					})
				}
			case *speechv1.InstallEngineEvent_Install:
				if e.Install != nil {
					declinedBy = cmp.Or(CleanText(e.Install.GetAbout()), CleanText(e.Install.GetProgram()), label)
				}
			case *speechv1.InstallEngineEvent_Error:
				errMsg = cmp.Or(CleanText(e.Error), "Failed to install "+label+".")
			case *speechv1.InstallEngineEvent_Done:
				if e.Done {
					gotDone = true
				}
			}
		}
		_ = stream.Close()

		wErr := wctx.Err()
		current := clearActive()
		if !current || !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			return
		}

		if declinedBy != "" && !gotDone {
			a.Notify("warning", title, "Install declined: "+declinedBy)
		} else if errMsg != "" {
			a.Notify("error", title, cleanWakeInstallError(errMsg))
		} else if streamErr != nil {
			canceled := errors.Is(streamErr, context.Canceled) || connect.CodeOf(streamErr) == connect.CodeCanceled || errors.Is(wErr, context.Canceled)
			if !canceled {
				a.Notify("error", title, cleanWakeInstallError(ErrorMessage(streamErr)))
			}
		} else if gotDone {
			a.Notify("success", title, "Installed "+label+".")
		}
		if onDone != nil && a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			onDone()
		}
	}()
}

func cleanWakeInstallError(raw string) string {
	return CleanCLIGuidance(raw)
}

// CleanCLIGuidance rewrites raw CLI slash command hints emitted in backend errors and notices
// into TUI-native view names while leaving URLs and POSIX paths intact.
func CleanCLIGuidance(raw string) string {
	s := strings.TrimSpace(CleanText(raw))
	if s == "" || !strings.Contains(s, "/") {
		return s
	}
	type cliTarget struct {
		view    string
		subcmds []string
	}
	targets := map[string]cliTarget{
		"programs":  {view: "System -> Programs", subcmds: []string{"install", "check", "update", "pin", "unpin", "remove", "reset", "lists", "list", "verify", "status"}},
		"wake":      {view: "Voice", subcmds: []string{"provider", "key", "phrase", "install", "on", "off", "status", "set", "test"}},
		"setup":     {view: "Setup", subcmds: []string{"start", "finish", "again", "resume", "rerun", "model", "skip", "unskip", "blank", "status", "reset", "continue", "modes", "next", "test", "reviewed"}},
		"settings":  {view: "Settings", subcmds: []string{"files", "show", "set", "reset", "list"}},
		"providers": {view: "Providers", subcmds: []string{"add", "connect", "list", "status", "login", "logout"}},
		"provider":  {view: "Providers", subcmds: []string{"add", "connect", "list", "status", "login", "logout"}},
		"llamacpp":  {view: "Local Models", subcmds: []string{"catalog", "refresh", "install", "status", "list", "download", "pull", "remove", "serve", "start", "stop"}},
		"local":     {view: "Local Models", subcmds: []string{"catalog", "refresh", "install", "status", "list", "download", "pull", "remove"}},
		"model":     {view: "Model picker", subcmds: []string{"list", "set", "reset", "status", "show", "switch", "default", "clear", "pick", "choose"}},
	}
	stopWords := []string{
		"or", "and", "to", "for", "in", "on", "at", "by", "as", "if", "of",
		"from", "with", "when", "then", "so", "that", "which", "where", "is",
		"are", "was", "be", "can", "may", "will", "should", "before", "after",
		"but", "not", "into", "onto", "about", "here", "there", "instead",
	}
	isBoundaryBefore := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '(' || b == '[' || b == '"' || b == '\'' || b == '`'
	}
	isBoundaryAfter := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '.' || b == ',' || b == ';' || b == ':' || b == '!' || b == '?' || b == ')' || b == ']' || b == '"' || b == '\'' || b == '`'
	}
	readTok := func(str string, pos int) (tok string, nextPos int, hitPunct bool, ok bool) {
		for pos < len(str) && (str[pos] == ' ' || str[pos] == '\t') {
			pos++
		}
		if pos >= len(str) || str[pos] == '\n' || str[pos] == '\r' {
			return "", pos, true, false
		}
		start := pos
		if str[pos] == '<' {
			end := strings.IndexByte(str[pos:], '>')
			if end > 0 {
				pos += end + 1
				tok = str[start:pos]
				hitPunct = pos < len(str) && (str[pos] == '.' || str[pos] == ',' || str[pos] == ';' || str[pos] == ':' || str[pos] == '!' || str[pos] == '?' || str[pos] == ')' || str[pos] == '`')
				return tok, pos, hitPunct, true
			}
		}
		for pos < len(str) && !isBoundaryAfter(str[pos]) {
			pos++
		}
		if pos == start {
			return "", pos, true, false
		}
		tok = str[start:pos]
		hitPunct = pos < len(str) && (str[pos] == '.' || str[pos] == ',' || str[pos] == ';' || str[pos] == ':' || str[pos] == '!' || str[pos] == '?' || str[pos] == ')' || str[pos] == '`')
		return tok, pos, hitPunct, true
	}

	for scanFrom := 0; scanFrom < len(s); {
		rel := strings.IndexByte(s[scanFrom:], '/')
		if rel < 0 {
			break
		}
		i := scanFrom + rel
		if i > 0 && !isBoundaryBefore(s[i-1]) {
			scanFrom = i + 1
			continue
		}
		cmdEnd := i + 1
		for cmdEnd < len(s) && ((s[cmdEnd] >= 'a' && s[cmdEnd] <= 'z') || (s[cmdEnd] >= 'A' && s[cmdEnd] <= 'Z')) {
			cmdEnd++
		}
		if cmdEnd == i+1 || (cmdEnd < len(s) && !isBoundaryAfter(s[cmdEnd])) {
			scanFrom = cmdEnd
			continue
		}
		cmd := strings.ToLower(s[i+1 : cmdEnd])
		target, ok := targets[cmd]
		if !ok {
			scanFrom = cmdEnd
			continue
		}

		start := i
		end := cmdEnd
		hasBacktick := start > 0 && s[start-1] == '`'
		if hasBacktick {
			start--
		}
		if end >= len(s) || (s[end] == ' ' || s[end] == '\t') {
			if tok, np, hp, tokOK := readTok(s, end); tokOK {
				if slices.Contains(target.subcmds, strings.ToLower(tok)) {
					end = np
					if !hp && (end >= len(s) || s[end] == ' ' || s[end] == '\t') {
						if arg, np2, _, argOK := readTok(s, end); argOK {
							if strings.HasPrefix(arg, "<") || !slices.Contains(stopWords, strings.ToLower(arg)) {
								end = np2
							}
						}
					}
				}
			}
		}
		if hasBacktick {
			if relClose := strings.IndexByte(s[end:], '`'); relClose >= 0 {
				tail := s[end : end+relClose]
				if !strings.ContainsAny(tail, "\n\r") {
					end = end + relClose + 1
				}
			}
		}

		repl := target.view
		prefix := s[:start]
		lowerPrefix := strings.ToLower(prefix)
		switch {
		case strings.HasSuffix(lowerPrefix, ", as in "):
			start -= len(", as in ")
			repl = " in " + target.view
		case strings.HasSuffix(lowerPrefix, " as in "):
			start -= len(" as in ")
			repl = " in " + target.view
		case strings.HasSuffix(lowerPrefix, " with "):
			start -= len(" with ")
			repl = " in " + target.view
		case strings.HasSuffix(lowerPrefix, " via "):
			start -= len(" via ")
			repl = " in " + target.view
		}

		s = s[:start] + repl + s[end:]
		scanFrom = start + len(repl)
	}
	return s
}

// CancelWakeInstall cancels any in-flight wake-word engine install and clears WakeInstall state.
func (a *App) CancelWakeInstall() {
	a.mu.Lock()
	cancel := a.wakeInstallCancel
	a.wakeInstallCancel = nil
	a.wakeInstallSeq++
	stopSeq := a.wakeInstallSeq
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.setWakeInstall(stopSeq, WakeInstallState{})
}

// StopVoice immediately closes any active or starting push-to-talk voice conversation.
func (a *App) StopVoice() {
	a.mu.Lock()
	conv := a.voiceConv
	cancel := a.voiceCancel
	a.voiceConv = nil
	a.voiceCancel = nil
	a.voiceSeq++
	stopSeq := a.voiceSeq
	a.mu.Unlock()
	a.setVoiceState(stopSeq, VoiceState{seq: stopSeq})
	if conv != nil {
		go func() {
			_ = conv.Close()
			if cancel != nil {
				cancel()
			}
		}()
	} else if cancel != nil {
		cancel()
	}
}

// ToggleVoice starts, releases, re-presses, hushes, resumes, or stops a push-to-talk voice turn using the root icebath SDK.
func (a *App) ToggleVoice() {
	a.toggleVoiceImpl(false, 0, false)
}

// ToggleVoiceFor controls voice only while expectedSwitchSeq is current and not mid-profile-switch.
// When expectActive is true and voice has already ended, it returns without starting a new recording.
func (a *App) ToggleVoiceFor(expectedSwitchSeq uint64, expectActive bool) {
	a.toggleVoiceImpl(true, expectedSwitchSeq, expectActive)
}

func (a *App) toggleVoiceImpl(checkSeq bool, expectedSwitchSeq uint64, expectActive bool) {
	a.mu.Lock()
	if a.ctx.Err() != nil || a.profileSwitching > 0 || (checkSeq && a.profileSwitchSeq != expectedSwitchSeq) {
		a.mu.Unlock()
		return
	}
	if a.voiceConv != nil {
		conv := a.voiceConv
		seq := a.voiceSeq
		a.mu.Unlock()
		stage := a.Voice.Get().Stage
		switch stage {
		case "Listening", "Hearing speech":
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq || !cur.Active {
					return cur
				}
				cur.Stage = "Transcribing"
				return cur
			})
			go func() {
				if err := conv.Release(); err != nil && !errors.Is(err, icebath.ErrVoiceEnded) {
					a.Notify("error", "Voice", ErrorMessage(err))
				}
			}()
		case "Idle", "Waiting for wake word":
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq || !cur.Active {
					return cur
				}
				cur.Stage = "Listening"
				cur.Partial = ""
				return cur
			})
			go func() {
				if err := conv.Press(); err != nil && !errors.Is(err, icebath.ErrVoiceEnded) {
					a.Notify("error", "Voice", ErrorMessage(err))
				}
			}()
		case "Speaking", "Thinking":
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq || !cur.Active {
					return cur
				}
				cur.Stage = "Idle"
				cur.Partial = ""
				return cur
			})
			go func() {
				if err := conv.Hush(); err != nil && !errors.Is(err, icebath.ErrVoiceEnded) {
					a.Notify("error", "Voice", ErrorMessage(err))
				}
			}()
		case "Paused":
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq || !cur.Active {
					return cur
				}
				cur.Stage = "Idle"
				return cur
			})
			go func() {
				if err := conv.Resume(); err != nil && !errors.Is(err, icebath.ErrVoiceEnded) {
					a.Notify("error", "Voice", ErrorMessage(err))
				}
			}()
		default:
			a.StopVoice()
		}
		return
	}
	if a.voiceCancel != nil {
		a.mu.Unlock()
		a.StopVoice()
		return
	}
	if expectActive {
		a.mu.Unlock()
		return
	}
	c := a.client
	if c == nil {
		a.mu.Unlock()
		a.Notify("error", "Voice", "Not connected to server.")
		return
	}
	vctx, vcancel := context.WithCancel(a.ctx)
	a.voiceSeq++
	seq := a.voiceSeq
	a.voiceCancel = vcancel
	sid := ""
	if a.sessionFol != nil {
		sid = a.sessionFol.Session()
	}
	startSwitchSeq := a.manualSwitchSeq
	startNewRev := a.newSessRev
	startLinkRev := a.linkRev
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()

	a.setVoiceState(seq, VoiceState{Active: true, Stage: "Starting", seq: seq})
	go func() {
		mic, spk := a.voiceAudioDevices(vctx, c, profile)
		if vctx.Err() != nil || !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			vcancel()
			a.mu.Lock()
			current := a.voiceSeq == seq
			var endSeq uint64
			if current {
				a.voiceCancel = nil
				a.voiceConv = nil
				a.voiceSeq++
				endSeq = a.voiceSeq
			}
			a.mu.Unlock()
			if current {
				a.setVoiceState(endSeq, VoiceState{seq: endSeq})
			}
			return
		}
		conv, err := c.PushToTalk(vctx, icebath.VoiceOptions{
			Profile:    profile,
			Session:    sid,
			Microphone: mic,
			Speaker:    spk,
			Events: func(ev *speechv1.DuplexEvent) {
				a.onVoiceEvent(seq, startSwitchSeq, startNewRev, startLinkRev, startRollbackSeq, ev)
			},
		})
		if err != nil {
			vcancel()
			a.mu.Lock()
			current := a.voiceSeq == seq
			stable := a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
			var endSeq uint64
			if current {
				a.voiceCancel = nil
				a.voiceConv = nil
				a.voiceSeq++
				endSeq = a.voiceSeq
			}
			a.mu.Unlock()
			if !current || a.ctx.Err() != nil {
				return
			}
			if !stable {
				a.setVoiceState(endSeq, VoiceState{seq: endSeq})
				return
			}
			msg := ErrorMessage(err)
			a.setVoiceState(endSeq, VoiceState{Error: msg, seq: endSeq})
			a.Notify("error", "Voice", msg)
			return
		}
		a.mu.Lock()
		if a.voiceSeq != seq || a.ctx.Err() != nil {
			a.mu.Unlock()
			_ = conv.Close()
			vcancel()
			return
		}
		if a.profileSwitching > 0 || a.profileSwitchSeq != startProfileSeq || a.switchRollbackSeq != startRollbackSeq {
			a.voiceCancel = nil
			a.voiceConv = nil
			a.voiceSeq++
			endSeq := a.voiceSeq
			a.mu.Unlock()
			_ = conv.Close()
			vcancel()
			a.setVoiceState(endSeq, VoiceState{seq: endSeq})
			return
		}
		a.voiceConv = conv
		a.mu.Unlock()

		if err := conv.Press(); err != nil && !errors.Is(err, icebath.ErrVoiceEnded) {
			a.mu.Lock()
			current := a.voiceSeq == seq
			var endSeq uint64
			if current {
				a.voiceConv = nil
				a.voiceCancel = nil
				a.voiceSeq++
				endSeq = a.voiceSeq
			}
			a.mu.Unlock()
			_ = conv.Close()
			vcancel()
			if current && a.ctx.Err() == nil {
				msg := ErrorMessage(err)
				a.setVoiceState(endSeq, VoiceState{Error: msg, seq: endSeq})
				a.Notify("error", "Voice", msg)
			}
			return
		}

		a.Voice.Update(func(cur VoiceState) VoiceState {
			if cur.seq != seq || !cur.Active {
				return cur
			}
			if cur.Stage == "" || cur.Stage == "Starting" || cur.Stage == "Idle" {
				cur.Stage = "Listening"
				cur.Partial = ""
			}
			return cur
		})

		<-conv.Done()
		a.mu.Lock()
		current := a.voiceSeq == seq
		var endSeq uint64
		if current {
			a.voiceConv = nil
			a.voiceCancel = nil
			a.voiceSeq++
			endSeq = a.voiceSeq
		}
		a.mu.Unlock()
		vcancel()
		if !current || a.ctx.Err() != nil {
			return
		}
		if errMsg := voiceEndError(conv.Ended(), conv.Err()); errMsg != "" {
			a.setVoiceState(endSeq, VoiceState{Error: errMsg, seq: endSeq})
			a.Notify("error", "Voice", errMsg)
		} else {
			a.setVoiceState(endSeq, VoiceState{seq: endSeq})
		}
	}()
}

func (a *App) voiceAudioDevices(parent context.Context, c *icebath.Client, profile string) (mic, spk string) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cfgSvc := configv1connect.NewConfigServiceClient(c.Conn())
	readKey := func(key string) string {
		resp, err := cfgSvc.Get(ctx, &configv1.GetRequest{Key: key, Profile: profile})
		if err != nil || resp == nil {
			return ""
		}
		return parseConfigDevice(resp.GetSetting().GetValue())
	}
	var (
		hereMic string
		wakeMic string
		hereSpk string
		wg      sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		hereMic = readKey("voice.here.input_device")
	}()
	go func() {
		defer wg.Done()
		wakeMic = readKey("wake_word.input_device")
	}()
	go func() {
		defer wg.Done()
		hereSpk = readKey("voice.here.output_device")
	}()
	wg.Wait()
	return cmp.Or(hereMic, wakeMic), hereSpk
}

func parseConfigDevice(raw string) string {
	return strings.TrimSpace(icebath.ValueText(raw))
}

func (a *App) setVoiceState(seq uint64, next VoiceState) {
	a.Voice.Update(func(cur VoiceState) VoiceState {
		if cur.seq > seq {
			return cur
		}
		next.seq = seq
		return next
	})
}

func (a *App) onVoiceEvent(seq, startSwitchSeq, startNewRev, startLinkRev, startRollbackSeq uint64, ev *speechv1.DuplexEvent) {
	if ev == nil {
		return
	}
	a.mu.Lock()
	if a.voiceSeq != seq {
		a.mu.Unlock()
		return
	}
	switch part := ev.GetEvent().(type) {
	case *speechv1.DuplexEvent_Ended:
		cancel := a.voiceCancel
		a.voiceConv = nil
		a.voiceCancel = nil
		a.voiceSeq++
		endSeq := a.voiceSeq
		a.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if errMsg := voiceEndError(part.Ended, nil); errMsg != "" {
			a.setVoiceState(endSeq, VoiceState{Error: errMsg, seq: endSeq})
			a.Notify("error", "Voice", errMsg)
		} else {
			a.setVoiceState(endSeq, VoiceState{seq: endSeq})
		}
	case *speechv1.DuplexEvent_State:
		a.mu.Unlock()
		if label := voiceStageLabel(part.State.GetStage()); label != "" {
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq {
					return cur
				}
				partial := cur.Partial
				if label == "Idle" || label == "Listening" {
					partial = ""
				}
				return VoiceState{Active: true, Stage: label, Partial: partial, seq: seq}
			})
		}
	case *speechv1.DuplexEvent_Partial:
		a.mu.Unlock()
		partial := CleanText(part.Partial)
		a.Voice.Update(func(cur VoiceState) VoiceState {
			if cur.seq != seq || !cur.Active {
				return cur
			}
			cur.Stage = "Hearing speech"
			if partial != "" {
				cur.Partial = partial
			}
			return cur
		})
	case *speechv1.DuplexEvent_Transcribed:
		a.mu.Unlock()
		if msg := CleanText(part.Transcribed.GetError()); msg != "" {
			a.Notify("warning", "Voice", msg)
		}
		text := CleanText(part.Transcribed.GetText())
		clearPartial := part.Transcribed.GetNoSpeech() ||
			part.Transcribed.GetDiscarded() ||
			part.Transcribed.GetFiltered() ||
			part.Transcribed.GetEcho()
		if text != "" || clearPartial {
			a.Voice.Update(func(cur VoiceState) VoiceState {
				if cur.seq != seq || !cur.Active {
					return cur
				}
				if text != "" {
					cur.Partial = text
				} else {
					cur.Partial = ""
				}
				return cur
			})
		}
	case *speechv1.DuplexEvent_Submitted:
		a.mu.Unlock()
		if nextID := part.Submitted.GetSessionId(); nextID != "" {
			a.openSessionIfUnchanged(nextID, "", startSwitchSeq, startNewRev, startLinkRev, startRollbackSeq)
		}
	case *speechv1.DuplexEvent_Notice:
		a.mu.Unlock()
		if msg := CleanText(part.Notice); msg != "" {
			a.Notify("info", "Voice", msg)
		}
	default:
		a.mu.Unlock()
	}
}

func voiceStageLabel(st speechv1.VoiceStage) string {
	switch st {
	case speechv1.VoiceStage_VOICE_STAGE_IDLE:
		return "Idle"
	case speechv1.VoiceStage_VOICE_STAGE_WAITING_WAKE:
		return "Waiting for wake word"
	case speechv1.VoiceStage_VOICE_STAGE_LISTENING:
		return "Listening"
	case speechv1.VoiceStage_VOICE_STAGE_HEARING:
		return "Hearing speech"
	case speechv1.VoiceStage_VOICE_STAGE_TRANSCRIBING:
		return "Transcribing"
	case speechv1.VoiceStage_VOICE_STAGE_THINKING:
		return "Thinking"
	case speechv1.VoiceStage_VOICE_STAGE_SPEAKING:
		return "Speaking"
	case speechv1.VoiceStage_VOICE_STAGE_PAUSED:
		return "Paused"
	default:
		return ""
	}
}

func voiceEndError(ended *speechv1.VoiceEnded, err error) string {
	if ended != nil {
		if msg := CleanText(ended.GetError()); msg != "" {
			return msg
		}
		switch ended.GetReason() {
		case speechv1.EndReason_END_REASON_FAILED:
			return "Voice conversation failed."
		case speechv1.EndReason_END_REASON_UNAVAILABLE:
			return "Voice mode is unavailable."
		}
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return ErrorMessage(err)
	}
	return ""
}

// WidgetKey returns a stable composite key scoping a widget by its extension and key.
func WidgetKey(w *extensionsv1.Widget) string {
	if w == nil || w.GetKey() == "" {
		return ""
	}
	if ext := w.GetExtension(); ext != "" {
		return ext + "/" + w.GetKey()
	}
	return w.GetKey()
}

// OpenWidget opens an extension widget and renders its views in the inspector.
func (a *App) OpenWidget(w *extensionsv1.Widget, arg string) {
	a.OpenWidgetSized(w, arg, widgetCols)
}

// OpenWidgetSized opens an extension widget with an explicit column width and renders its views in the inspector.
func (a *App) OpenWidgetSized(w *extensionsv1.Widget, arg string, cols int) {
	key := WidgetKey(w)
	if key == "" {
		return
	}
	if cols < 1 {
		cols = widgetCols
	}
	a.mu.Lock()
	c := a.client
	if a.ctx.Err() != nil || a.profileSwitching > 0 || a.widgets == nil {
		a.mu.Unlock()
		return
	}
	if c == nil {
		a.mu.Unlock()
		a.Notify("error", CleanText(cmp.Or(w.GetSpec().GetId(), w.GetKey())), "Not connected to server.")
		return
	}
	wctx, cancel := context.WithCancel(a.ctx)
	title := CleanText(cmp.Or(w.GetSpec().GetId(), w.GetKey()))
	aw := &ActiveWidget{Key: key, Title: title, Cancel: cancel, widget: w, cols: cols, rows: widgetRows}
	old := a.widgets[key]
	a.widgets[key] = aw
	startProfileSeq := a.profileSwitchSeq
	startRollbackSeq := a.switchRollbackSeq
	profile := a.profile
	a.mu.Unlock()

	if old != nil {
		if old.Cancel != nil {
			old.Cancel()
		}
		if old.Run != nil {
			old.Run.Close()
		}
	}
	a.publishOpenWidgets()

	go func() {
		if !a.CheckProfileStable(startProfileSeq, startRollbackSeq) {
			cancel()
			a.mu.Lock()
			current := a.widgets != nil && a.widgets[key] == aw
			if current {
				delete(a.widgets, key)
			}
			a.mu.Unlock()
			if current {
				a.publishOpenWidgets()
			}
			return
		}
		run, err := c.OpenWidget(wctx, w, icebath.WidgetOptions{
			Profile:  profile,
			Argument: arg,
			Cols:     cols,
			Rows:     widgetRows,
			Viewed: func(v *protocolv1.WidgetView) {
				a.mu.Lock()
				current := a.widgets != nil && a.widgets[key] == aw
				if current {
					aw.View = v
					aw.Error = ""
				}
				a.mu.Unlock()
				if current {
					a.publishOpenWidgets()
				}
			},
			Failed: func(ferr error) {
				a.mu.Lock()
				current := a.widgets != nil && a.widgets[key] == aw
				if current {
					aw.Error = CleanCLIGuidance(ErrorMessage(ferr))
				}
				a.mu.Unlock()
				if current {
					a.publishOpenWidgets()
				}
			},
		})
		if err != nil {
			cancel()
			a.mu.Lock()
			current := a.widgets != nil && a.widgets[key] == aw
			stable := a.ctx.Err() == nil && a.profileSwitching == 0 &&
				a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
			if current {
				delete(a.widgets, key)
			}
			a.mu.Unlock()
			if current {
				a.publishOpenWidgets()
				if stable && !errors.Is(err, context.Canceled) {
					a.Notify("error", title, CleanCLIGuidance(ErrorMessage(err)))
				}
			}
			return
		}
		a.mu.Lock()
		current := a.widgets != nil && a.widgets[key] == aw
		stable := a.ctx.Err() == nil && a.profileSwitching == 0 &&
			a.profileSwitchSeq == startProfileSeq && a.switchRollbackSeq == startRollbackSeq
		if current && !stable {
			delete(a.widgets, key)
		}
		var targetCols, targetRows int
		if current && stable {
			aw.Run = run
			if aw.cols != cols || aw.rows != widgetRows {
				targetCols, targetRows = aw.cols, aw.rows
			}
		}
		a.mu.Unlock()
		if !current || !stable {
			cancel()
			run.Close()
			if current {
				a.publishOpenWidgets()
			}
			return
		}
		if targetCols > 0 && targetRows > 0 {
			_ = run.Resize(targetCols, targetRows)
		}
		a.publishOpenWidgets()

		<-run.Done()
		cancel()
		a.mu.Lock()
		current = a.widgets != nil && a.widgets[key] == aw
		if current {
			delete(a.widgets, key)
		}
		a.mu.Unlock()
		if current {
			a.publishOpenWidgets()
		}
	}()
}

// ResizeWidget updates the display dimensions of an open extension widget if its size changed.
func (a *App) ResizeWidget(key string, cols, rows int) {
	if key == "" || cols < 1 {
		return
	}
	a.mu.Lock()
	aw, ok := a.widgets[key]
	if !ok || aw == nil {
		a.mu.Unlock()
		return
	}
	if rows < 1 {
		rows = cmp.Or(aw.rows, widgetRows)
	}
	if aw.cols == cols && aw.rows == rows {
		a.mu.Unlock()
		return
	}
	aw.cols = cols
	aw.rows = rows
	run := aw.Run
	a.mu.Unlock()
	if run != nil {
		_ = run.Resize(cols, rows)
	}
}

// CloseWidget closes an open extension widget by key.
func (a *App) CloseWidget(key string) {
	a.mu.Lock()
	aw, ok := a.widgets[key]
	if ok {
		delete(a.widgets, key)
	}
	a.mu.Unlock()
	if ok {
		if aw.Cancel != nil {
			aw.Cancel()
		}
		if aw.Run != nil {
			aw.Run.Close()
		}
		a.publishOpenWidgets()
	}
}

func widgetListed(w *extensionsv1.Widget, list []*extensionsv1.Widget) bool {
	if w == nil {
		return false
	}
	for _, listed := range list {
		if listed.GetExtension() == w.GetExtension() && listed.GetKey() == w.GetKey() {
			return listed.GetSpec().GetMode() == w.GetSpec().GetMode()
		}
	}
	return false
}

func (a *App) pruneUnlistedWidgets(seq uint64, list []*extensionsv1.Widget) {
	a.mu.Lock()
	if a.widgetsCatalogSeq != seq {
		a.mu.Unlock()
		return
	}
	var drop []*ActiveWidget
	for k, w := range a.widgets {
		if w == nil {
			delete(a.widgets, k)
			continue
		}
		if (w.Run != nil && !w.Run.Listed(list)) || (w.Run == nil && w.widget != nil && !widgetListed(w.widget, list)) {
			drop = append(drop, w)
			delete(a.widgets, k)
		}
	}
	a.mu.Unlock()
	if len(drop) == 0 {
		return
	}
	for _, w := range drop {
		if w.Cancel != nil {
			w.Cancel()
		}
		if w.Run != nil {
			w.Run.Close()
		}
	}
	a.publishOpenWidgets()
}

func (a *App) publishOpenWidgets() {
	a.mu.Lock()
	a.widgetsPublishSeq++
	seq := a.widgetsPublishSeq
	out := make([]*ActiveWidget, 0, len(a.widgets))
	for _, w := range a.widgets {
		cp := *w
		out = append(out, &cp)
	}
	a.mu.Unlock()
	slices.SortFunc(out, func(x, y *ActiveWidget) int { return strings.Compare(x.Key, y.Key) })
	a.OpenWids.Update(func(cur []*ActiveWidget) []*ActiveWidget {
		a.mu.Lock()
		current := a.widgetsPublishSeq == seq
		a.mu.Unlock()
		if !current {
			return cur
		}
		return out
	})
}

// noticeTitle extracts a leading slash command name for notification titles, falling back to fallback.
func noticeTitle(fallback, text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return fallback
	}
	idx := strings.IndexAny(trimmed, " \t\n:")
	cmd := trimmed
	if idx > 0 {
		cmd = trimmed[:idx]
	}
	if len(cmd) > 1 && !strings.ContainsRune(cmd[1:], '/') {
		return cmd
	}
	return fallback
}

// isTerminalTofuSymbol reports whether r is an emoji, media-control symbol, or variation selector
// that renders as a missing-glyph tofu box in standard monospace terminal fonts.
func isTerminalTofuSymbol(r rune) bool {
	if r == 0x200d || r == 0xfe0e || r == 0xfe0f {
		return true
	}
	if r >= 0x23e9 && r <= 0x23fa {
		return true
	}
	if r >= 0x1f000 && r <= 0x1faff {
		return true
	}
	return false
}

// CleanText strips ANSI escape sequences, unsafe control/bidi runes, and tofu-rendering emoji symbols
// while preserving newlines, tabs, and terminal-safe glyphs.
func CleanText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	strippedLeading := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) {
			next := s[i+1]
			if next == '[' {
				// CSI sequence: ESC [ ... final byte 0x40..0x7e
				i += 2
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
				continue
			}
			if next == ']' {
				// OSC sequence: ESC ] ... BEL or ST
				i += 2
				for i < len(s) {
					if s[i] == 0x07 {
						i++
						break
					}
					if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					i++
				}
				continue
			}
			i += 2
			continue
		}
		r := rune(s[i])
		size := 1
		if r >= 0x80 {
			r, size = utf8.DecodeRuneInString(s[i:])
		}
		i += size
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r == '\r' || unicode.IsControl(r) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			continue
		}
		if isTerminalTofuSymbol(r) {
			if b.Len() == 0 {
				strippedLeading = true
			}
			continue
		}
		if strippedLeading && r == ' ' && b.Len() == 0 {
			continue
		}
		strippedLeading = false
		b.WriteRune(r)
	}
	return b.String()
}
