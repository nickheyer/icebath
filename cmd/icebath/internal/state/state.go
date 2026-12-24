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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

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
	Phase      Phase
	Error      string
	Server     string
	Local      bool
	Profile    string
	Fell       string
	FellReason string
	Answers    bool
	Update     string
	SetupDue   bool
	SetupSaid  string
	Revision   uint64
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
	Seq       uint64
	Kind      slashv1.UiActionKind
	Target    string
	Argument  string
	Extension string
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

	mu                sync.Mutex
	client            *icebath.Client
	sessionStop       func()
	sessionCtx        context.Context
	sessionFol        *icebath.SessionFollower
	sessionGen        uint64
	codeStop          context.CancelFunc
	codeSeq           uint64
	codeSess          string
	secretStop        context.CancelFunc
	secretSeq         uint64
	voiceConv         *icebath.Conversation
	voiceCancel       context.CancelFunc
	voiceSeq          uint64
	wakeInstallCancel context.CancelFunc
	wakeInstallSeq    uint64
	storedSess        []*sessionsv1.Session
	liveSess          map[string]*agentv1.LiveSession
	sudoAsks          map[string]*terminalv1.SudoAsk
	codeAsks          map[string]*browserv1.CodeAsk
	secretAsks        map[string]*skillsv1.SecretAsk
	mcpOps            map[string]*mcpv1.Operation
	widgets           map[string]*ActiveWidget
	localCat          localCatalogSync
	lastSlashDir      string
	slashSeq          uint64
	chatInfoSeq       uint64
	sessionsSeq       uint64
	lastResizeSID     string
	lastResizeCols    int
	lastResizeRows    int
	takenSeq          uint64
	noticeSeq         uint64
	actionSeq         uint64
	sessionRev        uint64
	newSessRev        uint64
	manualSwitchSeq   uint64
	linkRev           uint64

	Link            *m.Store[Link]
	Sessions        *m.Store[[]SessionSummary]
	IncludeArchived *m.Store[bool]
	Active          *m.Store[SessionView]
	Asks            *m.Store[[]GlobalAsk]
	Processes       *m.Store[[]*terminalv1.Process]
	Widgets         *m.Store[[]*extensionsv1.Widget]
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
	if a.secretStop != nil {
		a.secretStop()
		a.secretStop = nil
	}
	a.secretSeq++
	if a.localCat.cancel != nil {
		a.localCat.cancel()
		a.localCat.cancel = nil
	}
	a.localCat.client = nil
	a.localCat.loading = false
	a.localCat.watching = false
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
		_ = voiceConv.Release()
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

// Notify pushes a user-facing notification into the Notices store.
func (a *App) Notify(level, title, text string) {
	text = CleanText(text)
	if text == "" {
		return
	}
	a.mu.Lock()
	a.noticeSeq++
	n := Notice{ID: a.noticeSeq, Level: level, Title: title, Text: text}
	a.mu.Unlock()
	a.Notices.Update(func(cur []Notice) []Notice {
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
		a.Link.Set(Link{Phase: PhaseFailed, Error: ErrorMessage(err)})
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
		a.mu.Unlock()
		_ = c.Close()
		return
	}
	a.client = c
	a.mu.Unlock()

	a.syncReach(c.Reach())
	a.startFollowers(c)
}

func (a *App) onClientEvent(ev icebath.Event) {
	switch ev.Kind {
	case icebath.EventJoined, icebath.EventFell, icebath.EventAnswers, icebath.EventProfile:
		a.syncReach(ev.Reach)
		if ev.Text != "" && ev.Kind != icebath.EventJoined {
			a.Notify("info", "Connection", ev.Text)
		}
		if ev.Kind == icebath.EventJoined || ev.Kind == icebath.EventProfile {
			if ev.Kind == icebath.EventJoined {
				a.mu.Lock()
				a.lastResizeSID = ""
				a.mu.Unlock()
			}
			go a.refreshMetadata()
			go a.refreshChatInfo(a.Active.Get().ID)
			if c := a.Client(); c != nil {
				a.startSkillSecrets(c)
			}
		}
	case icebath.EventNotice, icebath.EventRefused:
		if ev.Text != "" {
			a.Notify("warning", noticeTitle("Server", ev.Text), ev.Text)
		} else if ev.Err != nil {
			a.Notify("warning", "Server", ErrorMessage(ev.Err))
		}
	}
}

func (a *App) syncReach(r icebath.Reach) {
	a.mu.Lock()
	a.linkRev++
	rev := a.linkRev
	a.mu.Unlock()
	a.Link.Update(func(cur Link) Link {
		cur.Phase = PhaseConnected
		cur.Error = ""
		cur.Server = r.Server
		cur.Local = r.Local
		cur.Profile = r.Profile
		cur.Fell = r.Fell
		cur.FellReason = r.Why
		cur.Answers = r.Answers
		cur.Revision = rev
		return cur
	})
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

	// Widgets catalog stream.
	go func() {
		_ = c.FollowWidgets(a.ctx, icebath.ListFollow{}, func(list []*extensionsv1.Widget) {
			a.Widgets.Set(slices.Clone(list))
		})
	}()

	// Sessionless asks: sudo, MCP connections, skill secrets.
	// Browser 2FA codes require a session ID and are followed per open session in openSession.
	c.FollowSudo(a.ctx, &terminalv1.SudoAsksRequest{}, func(resp *terminalv1.SudoAsksResponse) {
		if resp == nil {
			return
		}
		a.mu.Lock()
		if ask := resp.GetAsk(); ask != nil && ask.GetId() != "" {
			a.sudoAsks[ask.GetId()] = ask
		}
		if done := resp.GetSettled(); done != "" {
			delete(a.sudoAsks, done)
		}
		a.mu.Unlock()
		a.publishAsks()
	}, icebath.FollowOptions{})

	c.FollowConnections(a.ctx, &mcpv1.WatchRequest{}, func(op *mcpv1.Operation, ended bool) {
		if op == nil || op.GetId() == "" {
			return
		}
		a.mu.Lock()
		if ended || op.GetSettled() != "" {
			delete(a.mcpOps, op.GetId())
		} else {
			a.mcpOps[op.GetId()] = op
		}
		a.mu.Unlock()
		a.publishAsks()
	}, icebath.FollowOptions{})

	a.startSkillSecrets(c)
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

func (a *App) startSkillSecrets(c *icebath.Client) {
	if c == nil {
		return
	}
	a.mu.Lock()
	if a.ctx.Err() != nil {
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
	go a.followSkillSecrets(sctx, c, seq)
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
			Title:  "Browser code for " + CleanText(c.GetSite()),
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
			Title:       "Secret for " + CleanText(s.GetSkill()) + " (" + CleanText(s.GetVariable()) + ")",
			Detail:      detail,
			Secret:      true,
			SecretScope: s.GetSkill(),
		})
	}
	for _, op := range a.mcpOps {
		var names []string
		for _, t := range op.GetTargets() {
			names = append(names, CleanText(t.GetName()))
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
	a.Asks.Set(out)
}

func (a *App) refreshMetadata() {
	a.refreshMetadataFor(sessionDirectory(a.Active.Get()))
}

func (a *App) refreshMetadataFor(dir string) {
	c := a.Client()
	if c == nil {
		return
	}
	a.mu.Lock()
	a.lastSlashDir = dir
	a.slashSeq++
	seq := a.slashSeq
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	if resp, err := slashv1connect.NewSlashServiceClient(c.Conn()).List(ctx, &slashv1.ListRequest{
		Surface: icebath.KindTUI,
		Folder:  dir,
	}); err == nil && resp != nil {
		a.mu.Lock()
		current := a.slashSeq == seq
		a.mu.Unlock()
		if current {
			a.SlashCmds.Set(resp.GetCommands())
		}
	}
}

func (a *App) maybeRefreshSlashForDir(dir string) {
	a.mu.Lock()
	if a.client == nil || a.lastSlashDir == dir {
		a.mu.Unlock()
		return
	}
	a.lastSlashDir = dir
	a.mu.Unlock()
	go a.refreshMetadataFor(dir)
}

func (a *App) refreshChatInfo(sid string) {
	c := a.Client()
	if c == nil {
		return
	}
	a.mu.Lock()
	a.chatInfoSeq++
	seq := a.chatInfoSeq
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	resp, err := agentv1connect.NewAgentServiceClient(c.Conn()).Chat(ctx, &agentv1.ChatRequest{
		SessionId: sid,
	})
	if err != nil || resp == nil {
		return
	}
	a.mu.Lock()
	if a.chatInfoSeq != seq {
		a.mu.Unlock()
		return
	}
	a.sessionRev++
	rev := a.sessionRev
	a.mu.Unlock()
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.ID != sid {
			return cur
		}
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
	c := a.Client()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	if resp, err := terminalv1connect.NewProcessServiceClient(c.Conn()).List(ctx, &terminalv1.ListRequest{}); err == nil && resp != nil {
		a.Processes.Set(resp.GetProcesses())
	}
}

func (a *App) refreshSessions() {
	c := a.Client()
	if c == nil {
		return
	}
	a.mu.Lock()
	a.sessionsSeq++
	seq := a.sessionsSeq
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
	if a.sessionsSeq != seq {
		a.mu.Unlock()
		return
	}
	a.storedSess = resp.GetSessions()
	a.mu.Unlock()
	a.publishSessions()
}

func (a *App) publishSessions() {
	a.mu.Lock()
	stored := slices.Clone(a.storedSess)
	live := make(map[string]*agentv1.LiveSession, len(a.liveSess))
	for k, v := range a.liveSess {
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
	if len(extra) == 0 {
		a.Sessions.Set(storedRows)
		return
	}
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
	rows := make([]SessionSummary, 0, len(storedRows)+len(extra))
	rows = append(rows, storedRows[:insertAt]...)
	rows = append(rows, extra...)
	rows = append(rows, storedRows[insertAt:]...)
	a.Sessions.Set(rows)
}

// OpenSession starts following the session with id (or clears to a new empty conversation when id is empty).
func (a *App) OpenSession(id string) {
	a.openSession(id, false, true)
}

func (a *App) openSession(id string, bumpNew, manual bool) {
	a.mu.Lock()
	curID := ""
	if a.sessionFol != nil {
		curID = a.sessionFol.Session()
	}
	if !bumpNew && id != "" && curID == id {
		a.mu.Unlock()
		return
	}
	switching := id != curID
	stopVoice := manual && switching && (a.voiceConv != nil || a.voiceCancel != nil)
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
			next := SessionView{Revision: rev, NewSessionRev: nrev, ManualSwitchSeq: mseq, sessionGen: gen}
			if cur.ID == "" && c != nil && (cur.ChatInfo.GetProfile() == "" || linkProf == "" || cur.ChatInfo.GetProfile() == linkProf) {
				next.ChatInfo = cur.ChatInfo
			}
			return next
		})
		if c != nil {
			go a.refreshChatInfo("")
			a.maybeRefreshSlashForDir(sessionDirectory(SessionView{}))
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
		return SessionView{ID: id, Revision: rev, NewSessionRev: nrev, ManualSwitchSeq: mseq, sessionGen: gen}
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
	risks := make(map[string]*agentv1.ToolRisk)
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
	st := tr.State()
	attached := slices.Clone(tr.Attached().GetStaged())
	control := tr.Control()

	var refreshChat bool
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.sessionGen > gen {
			return cur
		}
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
			Progress:        tr.Progress(),
			Risks:           risks,
			Failure:         tr.Failure(),
			Exhausted:       tr.Exhausted(),
			SignIn:          tr.SignIn(),
			Attached:        attached,
			Control:         control,
			Revision:        rev,
			NewSessionRev:   nrev,
			ManualSwitchSeq: mseq,
			sessionGen:      gen,
		}
		if cur.ID == id {
			next.ChatInfo = cur.ChatInfo
			next.TakenPrompt = cur.TakenPrompt
			next.TakenSeq = cur.TakenSeq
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
	if refreshChat {
		go a.refreshChatInfo(id)
	}
	if dir := st.GetDirectory(); dir != "" {
		a.maybeRefreshSlashForDir(dir)
	} else if tr.Settled() {
		a.maybeRefreshSlashForDir(sessionDirectory(SessionView{}))
	}
}

// NewSession opens a clean unsent conversation in the UI and signals editors to clear drafts.
func (a *App) NewSession() {
	a.openSession("", true, true)
}

// DeleteSession deletes session id on the server and clears it if currently open.
func (a *App) DeleteSession(id string) {
	c := a.Client()
	if c == nil || id == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		_, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Delete(ctx, &sessionsv1.DeleteRequest{Id: id})
		if err != nil {
			a.Notify("error", "Delete session", ErrorMessage(err))
			return
		}
		if a.Active.Get().ID == id {
			a.OpenSession("")
		}
		a.refreshSessions()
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
	c := a.Client()
	title = strings.TrimSpace(title)
	if c == nil || id == "" || title == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Rename(ctx, &sessionsv1.RenameRequest{
			Id:    id,
			Title: title,
		})
		if err != nil {
			a.Notify("error", "Rename session", ErrorMessage(err))
			return
		}
		shown := CleanText(cmp.Or(resp.GetTitle(), title))
		if a.Active.Get().ID == id {
			a.mu.Lock()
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
		a.Notify("success", "Rename session", fmt.Sprintf("Renamed to %q.", shown))
		a.refreshSessions()
	}()
}

// MarkSession updates pinned and archived flags on session id and refreshes the sessions list.
func (a *App) MarkSession(id string, pinned *bool, archived *bool) {
	c := a.Client()
	if c == nil || id == "" || (pinned == nil && archived == nil) {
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
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		_, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Mark(ctx, &sessionsv1.MarkRequest{
			Id:       id,
			Pinned:   pinCopy,
			Archived: archCopy,
		})
		if err != nil {
			a.Notify("error", "Session", ErrorMessage(err))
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
	c := a.Client()
	if c == nil || id == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		resp, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).Branch(ctx, &sessionsv1.BranchRequest{
			Id:     id,
			Source: icebath.KindTUI,
		})
		if err != nil {
			a.Notify("error", "Branch session", ErrorMessage(err))
			return
		}
		if branched := resp.GetSession(); branched != nil && branched.GetId() != "" {
			a.OpenSession(branched.GetId())
			if title := CleanText(branched.GetTitle()); title != "" {
				a.Notify("success", "Branch session", fmt.Sprintf("Opened branch %q.", title))
			} else {
				a.Notify("success", "Branch session", "Opened branched session.")
			}
		}
		a.refreshSessions()
	}()
}

// RemoveQueued removes a single queued message by id from the active session.
func (a *App) RemoveQueued(id string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" || id == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).RemoveQueued(ctx, &agentv1.RemoveQueuedRequest{
			SessionId: sid,
			Id:        id,
		}); err != nil {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// ClearQueue clears all queued messages on the active session.
func (a *App) ClearQueue() {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).ClearQueue(ctx, &agentv1.ClearQueueRequest{
			SessionId: sid,
		}); err != nil {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// ReleaseQueue releases held queued messages on the active session.
func (a *App) ReleaseQueue() {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).ReleaseQueue(ctx, &agentv1.ReleaseQueueRequest{
			SessionId: sid,
		}); err != nil {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// SteerQueued promotes a queued message by id to steer the running turn on the active session.
func (a *App) SteerQueued(id string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" || id == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).SteerQueued(ctx, &agentv1.SteerQueuedRequest{
			SessionId: sid,
			Id:        id,
		}); err != nil {
			a.Notify("error", "Queue", ErrorMessage(err))
		}
	}()
}

// DetachAttachment removes a staged attachment by id from the active session, or all staged attachments when id is empty.
func (a *App) DetachAttachment(id string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Detach(ctx, &agentv1.DetachRequest{
			SessionId: sid,
			Id:        id,
			All:       id == "",
		}); err != nil {
			a.Notify("error", "Attachments", ErrorMessage(err))
		}
	}()
}

// ResizeSession reports the terminal dimensions of the active session to the server.
func (a *App) ResizeSession(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	a.mu.Lock()
	if a.lastResizeSID == sid && a.lastResizeCols == cols && a.lastResizeRows == rows {
		a.mu.Unlock()
		return
	}
	a.lastResizeSID = sid
	a.lastResizeCols = cols
	a.lastResizeRows = rows
	a.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Resize(ctx, &agentv1.ResizeRequest{
			SessionId: sid,
			Columns:   int32(cols),
			Rows:      int32(rows),
		}); err != nil {
			a.mu.Lock()
			if a.lastResizeSID == sid && a.lastResizeCols == cols && a.lastResizeRows == rows {
				a.lastResizeSID = ""
			}
			a.mu.Unlock()
		}
	}()
}

// PauseSubagents pauses or resumes subagents running under the active session.
func (a *App) PauseSubagents(paused bool) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		resp, err := agentv1connect.NewAgentServiceClient(c.Conn()).Pause(ctx, &agentv1.PauseRequest{
			SessionId: sid,
			Paused:    paused,
		})
		if err != nil {
			a.Notify("error", "Subagents", ErrorMessage(err))
			a.bumpActiveRevision(sid)
			return
		}
		if resp != nil && resp.GetPaused() != paused {
			a.bumpActiveRevision(sid)
		}
	}()
}

func (a *App) bumpActiveRevision(sid string) {
	if sid == "" || a.Active.Get().ID != sid {
		return
	}
	a.mu.Lock()
	a.sessionRev++
	rev := a.sessionRev
	a.mu.Unlock()
	a.Active.Update(func(cur SessionView) SessionView {
		if cur.ID != sid {
			return cur
		}
		cur.Revision = max(cur.Revision+1, rev)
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
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	c := a.Client()
	if c == nil {
		a.Notify("warning", "Offline", "Not connected to an icebath server yet.")
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		active := a.Active.Get()
		sid := active.ID
		agents := agentv1connect.NewAgentServiceClient(c.Conn())

		req := &agentv1.SendRequest{
			SessionId: sid,
			Text:      text,
			Surface:   icebath.KindTUI,
		}
		if sid == "" {
			wd, _ := os.Getwd()
			req.Start = &agentv1.NewSession{Directory: wd}
			if env, err := c.Environment(ctx, ""); err == nil && env != nil {
				req.ClientEnv = env.Env
				req.ClientHost = env.Host
				req.Launched = env.Launched
			}
		}
		resp, err := agents.Send(ctx, req)
		if err != nil {
			title := "Send"
			if strings.HasPrefix(text, "/") {
				if cmd, _, _ := strings.Cut(text, " "); len(cmd) > 1 && !strings.ContainsRune(cmd[1:], '/') {
					title = cmd
				}
			}
			a.Notify("error", title, ErrorMessage(err))
			return
		}
		if resp != nil {
			if nextID := resp.GetSessionId(); nextID != "" && nextID != sid {
				a.openSession(nextID, false, false)
			}
			if act := resp.GetUiAction(); act != nil && act.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED {
				a.emitAction(act)
			}
		}
	}()
}

func (a *App) emitAction(act *slashv1.UiAction) {
	if act == nil || act.GetKind() == slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED {
		return
	}
	if act.GetKind() == slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION {
		go func() {
			if _, err := icebath.OpenAction(a.ctx, act, nil); err != nil {
				a.Notify("error", "Open link", ErrorMessage(err))
			}
		}()
		return
	}
	a.mu.Lock()
	a.actionSeq++
	seq := a.actionSeq
	a.mu.Unlock()
	a.Actions.Set(UIAction{
		Seq:       seq,
		Kind:      act.GetKind(),
		Target:    act.GetTarget(),
		Argument:  act.GetArgument(),
		Extension: act.GetExtension(),
	})
}

// Stop cancels the running turn in the active session.
func (a *App) Stop() {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Stop(ctx, &agentv1.StopRequest{SessionId: sid}); err != nil {
			a.Notify("error", "Stop", ErrorMessage(err))
		}
	}()
}

// Approve approves a pending tool approval in the active session.
func (a *App) Approve(approvalID string, scope agentv1.ApprovalScope) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Approve(ctx, &agentv1.ApproveRequest{
			SessionId: sid,
			Id:        approvalID,
			Scope:     scope,
		})
		if err != nil {
			a.Notify("error", "Approve", ErrorMessage(err))
		}
	}()
}

// Deny denies a pending tool approval in the active session.
func (a *App) Deny(approvalID, reason string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Deny(ctx, &agentv1.DenyRequest{
			SessionId: sid,
			Id:        approvalID,
			Reason:    reason,
		})
		if err != nil {
			a.Notify("error", "Deny", ErrorMessage(err))
		}
	}()
}

// AnswerQuestion answers one question in a pending question batch.
func (a *App) AnswerQuestion(batchID, questionID string, values []string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).Answer(ctx, &agentv1.AnswerRequest{
			SessionId:  sid,
			Id:         batchID,
			QuestionId: questionID,
			Answer:     &agentv1.Answer{Values: values},
		})
		if err != nil {
			a.Notify("error", "Answer", ErrorMessage(err))
		}
	}()
}

// DismissQuestions dismisses the active question batch.
func (a *App) DismissQuestions(batchID string) {
	c := a.Client()
	sid := a.Active.Get().ID
	if c == nil || sid == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).Dismiss(ctx, &agentv1.DismissRequest{
			SessionId: sid,
			Id:        batchID,
		}); err != nil {
			a.Notify("error", "Dismiss", ErrorMessage(err))
		}
	}()
}

// AnswerSudo answers a pending sudo password prompt.
func (a *App) AnswerSudo(id, password string) {
	c := a.Client()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := terminalv1connect.NewSudoServiceClient(c.Conn()).Answer(ctx, &terminalv1.AnswerSudoRequest{
			Id:       id,
			Password: password,
		}); err != nil {
			a.Notify("error", "Sudo", ErrorMessage(err))
		}
	}()
}

// AnswerBrowserCode answers a pending browser verification code prompt.
func (a *App) AnswerBrowserCode(id, code string) {
	c := a.Client()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		resp, err := browserv1connect.NewBrowserServiceClient(c.Conn()).Code(ctx, &browserv1.CodeRequest{
			Id:   id,
			Code: code,
		})
		if err != nil {
			a.Notify("error", "Browser code", ErrorMessage(err))
			return
		}
		if !resp.GetAccepted() {
			a.Notify("warning", "Browser code", "Verification code was not accepted.")
		}
	}()
}

// DismissBrowserCode removes a dismissed browser verification code prompt from the local ask queue.
func (a *App) DismissBrowserCode(id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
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
func (a *App) AnswerSkillSecret(id, value string) {
	c := a.Client()
	if c == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := skillsv1connect.NewSkillsServiceClient(c.Conn()).AnswerSecret(ctx, &skillsv1.AnswerSecretRequest{
			Id:    id,
			Value: value,
		}); err != nil {
			a.Notify("error", "Skill secret", ErrorMessage(err))
		}
	}()
}

// RespondMCP approves or skips all targets in a pending MCP connection operation.
func (a *App) RespondMCP(op *mcpv1.Operation, connectAll bool) {
	c := a.Client()
	if c == nil || op == nil {
		return
	}
	go func() {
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
		}); err != nil {
			a.Notify("error", "MCP", ErrorMessage(err))
		}
	}()
}

// SetModel switches the model on the active session (or profile default if none open).
func (a *App) SetModel(provider, model string) {
	c := a.Client()
	if c == nil {
		return
	}
	sid := a.Active.Get().ID
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		reach := ""
		if sid == "" {
			reach = "global"
		}
		_, err := agentv1connect.NewAgentServiceClient(c.Conn()).SetModel(ctx, &agentv1.SetModelRequest{
			SessionId: sid,
			Provider:  provider,
			Model:     model,
			Reach:     reach,
		})
		if err != nil {
			a.Notify("error", "Model", ErrorMessage(err))
			return
		}
		if provider != "" {
			a.Notify("success", "Model", fmt.Sprintf("Switched to %s (%s).", model, provider))
		} else {
			a.Notify("success", "Model", fmt.Sprintf("Switched to %s.", model))
		}
		a.refreshChatInfo(sid)
	}()
}

// SetEffort updates reasoning effort on the active session.
func (a *App) SetEffort(effort string) {
	c := a.Client()
	if c == nil {
		return
	}
	sid := a.Active.Get().ID
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
		defer cancel()
		if _, err := agentv1connect.NewAgentServiceClient(c.Conn()).SetEffort(ctx, &agentv1.SetEffortRequest{
			SessionId: sid,
			Effort:    effort,
		}); err != nil {
			a.Notify("error", "Effort", ErrorMessage(err))
			return
		}
		a.refreshChatInfo(sid)
	}()
}

// SwitchProfile switches the window's active profile via the root icebath SDK.
func (a *App) SwitchProfile(profile string) {
	c := a.Client()
	if c == nil || profile == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		if err := c.Switch(ctx, profile); err != nil {
			a.Notify("error", "Profile", ErrorMessage(err))
			return
		}
		a.StopVoice()
		a.CancelWakeInstall()
		a.OpenSession("")
		a.refreshSessions()
		a.Notify("success", "Profile", "Switched to "+profile+".")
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
	if c == nil || a.ctx.Err() != nil || a.wakeInstallCancel != nil {
		a.mu.Unlock()
		return
	}
	wctx, wcancel := context.WithTimeout(a.ctx, 10*time.Minute)
	a.wakeInstallSeq++
	seq := a.wakeInstallSeq
	a.wakeInstallCancel = wcancel
	a.mu.Unlock()

	label := cmp.Or(CleanText(engine), "wake-word engine")
	title := cmp.Or(CleanText(engine), "Wake Word")
	a.setWakeInstall(seq, WakeInstallState{
		Active: true,
		Engine: engine,
		Step:   "Installing " + label + "...",
	})

	profile := a.Link.Get().Profile
	sid := a.Active.Get().ID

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
			canceled := errors.Is(err, context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled || errors.Is(wErr, context.Canceled)
			if current && a.ctx.Err() == nil && !canceled {
				a.Notify("error", title, ErrorMessage(err))
			}
			if current && onDone != nil {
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
		if !current || a.ctx.Err() != nil {
			return
		}

		if declinedBy != "" && !gotDone {
			a.Notify("warning", title, "Install declined: "+declinedBy)
		} else if errMsg != "" {
			a.Notify("error", title, errMsg)
		} else if streamErr != nil {
			canceled := errors.Is(streamErr, context.Canceled) || connect.CodeOf(streamErr) == connect.CodeCanceled || errors.Is(wErr, context.Canceled)
			if !canceled {
				a.Notify("error", title, ErrorMessage(streamErr))
			}
		} else if gotDone {
			a.Notify("success", title, "Installed "+label+".")
		}
		if onDone != nil {
			onDone()
		}
	}()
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

// StopVoice immediately releases and closes any active or starting push-to-talk voice conversation.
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
			_ = conv.Release()
			_ = conv.Close()
			if cancel != nil {
				cancel()
			}
		}()
	} else if cancel != nil {
		cancel()
	}
}

// ToggleVoice starts, releases, re-presses, or stops a push-to-talk voice turn using the root icebath SDK.
func (a *App) ToggleVoice() {
	a.mu.Lock()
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
		case "Idle":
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
	c := a.client
	if c == nil || a.ctx.Err() != nil {
		a.mu.Unlock()
		return
	}
	vctx, vcancel := context.WithCancel(a.ctx)
	a.voiceSeq++
	seq := a.voiceSeq
	a.voiceCancel = vcancel
	a.mu.Unlock()

	sid := a.Active.Get().ID
	a.setVoiceState(seq, VoiceState{Active: true, Stage: "Starting", seq: seq})
	go func() {
		mic, spk := a.voiceAudioDevices(vctx, c)
		if vctx.Err() != nil {
			a.mu.Lock()
			if a.voiceSeq == seq {
				a.voiceCancel = nil
				a.voiceConv = nil
				a.voiceSeq++
			}
			a.mu.Unlock()
			return
		}
		conv, err := c.PushToTalk(vctx, icebath.VoiceOptions{
			Session:    sid,
			Microphone: mic,
			Speaker:    spk,
			Events: func(ev *speechv1.DuplexEvent) {
				a.onVoiceEvent(seq, ev)
			},
		})
		if err != nil {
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
			if !current || a.ctx.Err() != nil {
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

func (a *App) voiceAudioDevices(parent context.Context, c *icebath.Client) (mic, spk string) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	cfgSvc := configv1connect.NewConfigServiceClient(c.Conn())
	readKey := func(key string) string {
		resp, err := cfgSvc.Get(ctx, &configv1.GetRequest{Key: key})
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
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if u, err := strconv.Unquote(s); err == nil {
			s = u
		}
	} else if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.EqualFold(s, "default") || strings.EqualFold(s, "null") || s == "~" {
		return ""
	}
	return s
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

func (a *App) onVoiceEvent(seq uint64, ev *speechv1.DuplexEvent) {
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
		if nextID := part.Submitted.GetSessionId(); nextID != "" && a.Active.Get().ID == "" {
			a.openSession(nextID, false, false)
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

// OpenWidget opens an extension widget and renders its views in the inspector.
func (a *App) OpenWidget(w *extensionsv1.Widget, arg string) {
	a.OpenWidgetSized(w, arg, widgetCols)
}

// OpenWidgetSized opens an extension widget with an explicit column width and renders its views in the inspector.
func (a *App) OpenWidgetSized(w *extensionsv1.Widget, arg string, cols int) {
	if w == nil || w.GetKey() == "" {
		return
	}
	if cols < 1 {
		cols = widgetCols
	}
	a.mu.Lock()
	c := a.client
	if c == nil || a.ctx.Err() != nil || a.widgets == nil {
		a.mu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(a.ctx)
	key := w.GetKey()
	title := CleanText(cmp.Or(w.GetSpec().GetId(), w.GetKey()))
	aw := &ActiveWidget{Key: key, Title: title, Cancel: cancel, cols: cols, rows: widgetRows}
	old := a.widgets[key]
	a.widgets[key] = aw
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
		run, err := c.OpenWidget(wctx, w, icebath.WidgetOptions{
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
					aw.Error = ErrorMessage(ferr)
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
			if current {
				delete(a.widgets, key)
			}
			a.mu.Unlock()
			if current {
				a.publishOpenWidgets()
				if a.ctx.Err() == nil && !errors.Is(err, context.Canceled) {
					a.Notify("error", title, ErrorMessage(err))
				}
			}
			return
		}
		a.mu.Lock()
		current := a.widgets != nil && a.widgets[key] == aw
		var targetCols, targetRows int
		if current {
			aw.Run = run
			if aw.cols != cols || aw.rows != widgetRows {
				targetCols, targetRows = aw.cols, aw.rows
			}
		}
		a.mu.Unlock()
		if !current {
			cancel()
			run.Close()
			return
		}
		if targetCols > 0 && targetRows > 0 {
			_ = run.Resize(targetCols, targetRows)
		}
		a.publishOpenWidgets()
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

func (a *App) publishOpenWidgets() {
	a.mu.Lock()
	out := make([]*ActiveWidget, 0, len(a.widgets))
	for _, w := range a.widgets {
		cp := *w
		out = append(out, &cp)
	}
	a.mu.Unlock()
	slices.SortFunc(out, func(x, y *ActiveWidget) int { return strings.Compare(x.Key, y.Key) })
	a.OpenWids.Set(out)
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

// CleanText strips ANSI escape sequences and unsafe control/bidi runes while preserving newlines and tabs.
func CleanText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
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
			for _, rr := range s[i:] {
				r = rr
				size = len(string(rr))
				break
			}
		}
		i += size
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r == '\r' || unicode.IsControl(r) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
