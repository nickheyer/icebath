// Package harness exposes the public frontend contract and entry points for running the headless icebath core with a custom UI.
package harness

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/server"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Protocol HTTP header names carried on icebath ConnectRPC requests.
const (
	// HeaderProfile carries the active profile name for a request.
	HeaderProfile = "Icebath-Profile"
	// HeaderWindow carries the stable window identifier for a request.
	HeaderWindow = "Icebath-Window"
	// HeaderLanguage carries the active UI language identifier for a request.
	HeaderLanguage = "Icebath-Language"
	// HeaderYolo indicates that the caller runs in yolo mode without approval prompts.
	HeaderYolo = "Icebath-Yolo"
)

// Device execution modes controlling whether a remote server may run tools on this computer.
const (
	// DeviceOff disables remote execution on this computer.
	DeviceOff = "off"
	// DeviceAsk prompts the user before each remote execution on this computer.
	DeviceAsk = "ask"
	// DeviceAlways permits remote execution on this computer without prompting.
	DeviceAlways = "always"
)

// Server-to-client request kinds negotiated through ClientInfo.HandledRequests.
const (
	// RequestApproval handles tool approval prompts from the server.
	RequestApproval = "approval"
	// RequestBrowserCode handles browser verification code prompts from the server.
	RequestBrowserCode = "browser_code"
	// RequestClarify handles clarifying questions from the agent.
	RequestClarify = "clarify"
	// RequestDoctor handles window-side doctor check requests over DoctorWindowService.
	RequestDoctor = "doctor"
	// RequestSecret handles secret value prompts from the server.
	RequestSecret = "secret"
	// RequestStatus handles window-side status section requests over StatusWindowService.
	RequestStatus = "status"
	// RequestSudo handles sudo password prompts from the server.
	RequestSudo = "sudo"
)

// Frontend is a user-facing UI such as a terminal or desktop app that communicates with icebath through the ConnectRPC client.
// When nil, icebath runs headless as a server or CLI.
type Frontend interface {
	// Run executes the frontend until exit. Returning *Rejoin requests reconnection for another profile.
	Run(ctx context.Context, conn *connect.Client) error
}

// Seated is an optional interface for frontends that need the Host handle before the first connection.
type Seated interface {
	Seat(host Host)
}

// Reacher is an optional interface for frontends that track connection target changes in order. Implementations must return quickly.
type Reacher interface {
	Reached(reach Reach)
}

// Sayer is an optional interface for frontends that display startup warnings and connection notices.
type Sayer interface {
	Say(text string)
}

// Shedder is an optional interface for frontends that release cached rendering memory. When all is false, only cheap-to-rebuild state
// should be freed.
type Shedder interface {
	Shed(all bool)
}

// Mover is an optional interface for frontends that can save layout and exit with *Rejoin when switching profiles. Otherwise the harness
// cancels the run context with *Rejoin as its cause (context.Cause), which tells a profile switch, after which Run is called again
// on the new connection, from the process ending.
type Mover interface {
	Move(profile string)
}

// Speaker is an optional interface for frontends that localize UI text using the resolved language.
type Speaker interface {
	Speak(language *lang.Language)
}

// Consenter is an optional interface for frontends that can ask the user about one action a server on another machine wants to take on
// this computer. It should answer DeviceDeny when ctx ends.
type Consenter interface {
	Consent(ctx context.Context, ask DeviceConsent) DeviceDecision
}

// DoctorChecker is an optional interface for frontends that answer window-side doctor checks over DoctorWindowService.
type DoctorChecker interface {
	DoctorChecks(ctx context.Context, req *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error)
}

// StatusReporter is an optional interface for frontends that supply window-side status sections over StatusWindowService.
type StatusReporter interface {
	StatusSections(ctx context.Context, req *statusv1.ReportRequest) (*statusv1.AnswerRequest, error)
}

// LocaleCarrier is an optional interface for frontends that bundle translation catalogs for their own words.
// Locales returns a filesystem holding a locales folder, laid out as icebath lays out its own catalogs.
type LocaleCarrier interface {
	Locales() fs.FS
}

// MarkdownDrawer is an optional interface for frontends that supply themed markdown rendering for CLI output.
type MarkdownDrawer interface {
	Markdown(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string
}

// SessionPicker is an optional interface for frontends that supply an interactive session picker for CLI browse.
type SessionPicker interface {
	PickSession(ctx context.Context, attended bool, sessions []*sessionsv1.Session,
		remove func(session *sessionsv1.Session) error) (string, bool)
}

// ClientInfo describes a frontend's identity and capabilities during declaration. The server displays windows under this label,
// without granting extra privileges. Invalid fields are normalized instead of rejected (names are lowercased with invalid
// character runs collapsed to "-") and logged as warnings so windows still receive server prompts and approvals.
type ClientInfo struct {
	// Name is the frontend's own name: 1 to 64 characters of a-z, 0-9, ".", "_" and "-" that start with a letter or a digit, matching
	// ^[a-z0-9][a-z0-9._-]{0,63}$. Empty declares icebath.
	Name string
	// Kind is one of desktop, webapp, tui, cli, and mobile. Another kind up to 32 characters is accepted and left off the label.
	// Empty leaves the kind unset for a window. Non-window CLI calls always declare cli.
	Kind string
	// Version is the frontend's own version: 1 to 64 printable ASCII characters without spaces. Empty declares the version of the
	// icebath build the frontend runs on.
	Version string
	// DesktopLocal declares a desktop app on the same machine as the server.
	DesktopLocal bool
	// HandledRequests lists server-to-client request kinds this frontend handles using the Request* constants.
	// Empty accepts all core request kinds. Entries are trimmed and lowercased, an entry that is not a capability identifier the
	// server takes is left out with a warning, and a list with no entry left handles no kind.
	HandledRequests []string
	// ClientFeatures lists named client capabilities supported by this frontend, normalized as HandledRequests is. A command run
	// without a window declares none.
	ClientFeatures []string
}

// Identifier is an optional interface for frontends that declare a custom client identity or capabilities.
type Identifier interface {
	ClientInfo() ClientInfo
}

// Rejoin signals that the frontend must reconnect to another server for Profile.
type Rejoin struct {
	Profile string
}

// Error implements the error interface for Rejoin.
func (r *Rejoin) Error() string {
	return "reconnecting for profile " + r.Profile
}

// Open identifies a session displayed in a frontend window.
type Open struct {
	Profile string
	ID      string
}

// Reach describes the frontend's current server connection state.
type Reach struct {
	// Profile is the active profile for this connection.
	Profile string
	// Server is the remote server address, or empty when using the local in-process server.
	Server string
	// Local reports that Server is the server of this settings folder on this machine, which shares this process's profile settings.
	Local bool
	// Fell is the configured remote server address while temporarily falling back to the local server, or empty otherwise.
	Fell string
	// Why is the sentence that says why the frontend uses the local server instead of the server at Fell: that server did not
	// answer, or work under way on the local server held the move. Empty when Fell is.
	Why string
	// Answers reports whether the fallback remote server is reachable again.
	Answers bool
	// Move switches the frontend to the remote server if open sessions allow it, or nil when Fell is empty.
	Move func(open []Open) error
}

// SwitchBlock describes active local server work that prevents switching profiles or servers.
type SwitchBlock struct {
	WorkingSessions  int
	WaitingSessions  int
	RunningSubagents int
	ProfileBusy      string
}

// Summary describes the blocking work in plain English ending with action, or returns empty when nothing blocks the switch.
func (b *SwitchBlock) Summary(action string) string {
	if b == nil {
		return ""
	}
	return server.Work{Working: b.WorkingSessions, Waiting: b.WaitingSessions, Subagents: b.RunningSubagents, Held: b.ProfileBusy}.
		Summary(true, action)
}

// DeviceConsent describes one tool action a remote server wants to run on this computer.
type DeviceConsent struct {
	Profile, Session      string
	Tool, Summary, Detail string
}

// DeviceDecision is the user's answer to a DeviceConsent prompt.
type DeviceDecision int

// Device consent decision values returned by Consenter.Consent.
const (
	// DeviceDeny refuses the tool call.
	DeviceDeny DeviceDecision = iota
	// DeviceAllowOnce allows this one tool call.
	DeviceAllowOnce
	// DeviceAllowSession allows this and later calls of the same session until the grant expires or the mode changes.
	DeviceAllowSession
)

// Host exposes window identity, active profile, language, request timing, device mode, and reach state to a Frontend.
type Host interface {
	WindowID() string
	Profile() string
	UseProfile(profile string)
	Language() string
	SetLanguage(id string)
	Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool)
	Restarting(say func())
	Settle(ctx context.Context, conn *connect.Client) error
	RequestWait() time.Duration
	DeviceMode() string
	SetDeviceMode(mode string) error
	ResumeToken() string
	Reach() Reach
}

// LocalHost extends Host with operations available only when the frontend shares a local host process on this machine.
type LocalHost interface {
	Host
	LocalClient() *connect.Client
	Backend(profile string) (string, error)
	SetBackend(profile, address string) error
	CheckSwitch(ctx context.Context, profile, backend string) (*SwitchBlock, error)
	NeedsRejoin(ctx context.Context, profile string) bool
	ShellEnv(profile string) []string
}

// AsLocalHost returns h as a LocalHost when h supports local-process host operations.
func AsLocalHost(h Host) (LocalHost, bool) {
	if h == nil {
		return nil, false
	}
	local, ok := h.(LocalHost)
	return local, ok
}

type localHost struct {
	term *kernel.Terminal
}

func (h *localHost) WindowID() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.ID()
	}
	return ""
}

func (h *localHost) Profile() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.Profile()
	}
	return ""
}

func (h *localHost) UseProfile(profile string) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Use(profile)
	}
}

func (h *localHost) Language() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.Language()
	}
	return ""
}

func (h *localHost) SetLanguage(id string) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Speak(id)
	}
}

func (h *localHost) Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Waits(wait, ask)
	}
}

func (h *localHost) Restarting(say func()) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Restarting(say)
	}
}

func (h *localHost) Settle(ctx context.Context, conn *connect.Client) error {
	if h == nil || h.term == nil {
		return nil
	}
	if w := h.term.Window(); w != nil {
		return w.Settle(ctx, conn)
	}
	return nil
}

func (h *localHost) RequestWait() time.Duration {
	if h == nil || h.term == nil {
		return 0
	}
	return h.term.RequestWait()
}

func (h *localHost) DeviceMode() string {
	if h == nil || h.term == nil {
		return DeviceOff
	}
	return h.term.DeviceMode()
}

func (h *localHost) SetDeviceMode(mode string) error {
	if h == nil || h.term == nil {
		return errors.New("This window is not attached to a harness host.")
	}
	return h.term.SetDeviceMode(mode)
}

func (h *localHost) ResumeToken() string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.ResumeToken()
}

func (h *localHost) Reach() Reach {
	if h == nil || h.term == nil {
		return Reach{}
	}
	return convertReach(h.term.Reach())
}

func (h *localHost) LocalClient() *connect.Client {
	if h == nil || h.term == nil {
		return nil
	}
	return h.term.LocalClient()
}

func (h *localHost) Backend(profile string) (string, error) {
	if h == nil || h.term == nil {
		return "", nil
	}
	return h.term.Backend(profile)
}

func (h *localHost) SetBackend(profile, address string) error {
	if h == nil || h.term == nil {
		return errors.New("This window is not attached to a harness host.")
	}
	return h.term.SetBackend(profile, address)
}

func (h *localHost) CheckSwitch(ctx context.Context, profile, backend string) (*SwitchBlock, error) {
	if h == nil || h.term == nil {
		return nil, nil
	}
	work := h.term.CheckSwitch(ctx, profile, backend)
	if work == nil {
		return nil, nil
	}
	return &SwitchBlock{
		WorkingSessions:  work.Working,
		WaitingSessions:  work.Waiting,
		RunningSubagents: work.Subagents,
		ProfileBusy:      work.Held,
	}, nil
}

func (h *localHost) NeedsRejoin(ctx context.Context, profile string) bool {
	if h == nil || h.term == nil {
		return false
	}
	return h.term.NeedsRejoin(ctx, profile)
}

func (h *localHost) ShellEnv(profile string) []string {
	if h == nil || h.term == nil {
		return nil
	}
	return h.term.ShellEnv(profile)
}

// adapt wraps a public Frontend in a kernel.Frontend. The adapter implements every optional kernel interface, and each accessor
// returns nil when front lacks that ability.
func adapt(front Frontend) kernel.Frontend {
	if front == nil {
		return nil
	}
	return &kernelAdapter{front: front}
}

type kernelAdapter struct {
	front Frontend
}

func (a *kernelAdapter) Attach(prog *kernel.Program) {
	if attacher, ok := a.front.(kernel.Attacher); ok {
		attacher.Attach(prog)
	}
}

// Run executes the frontend under a derived context canceled with the same cause as the kernel context,
// translating internal *kernel.Rejoin causes into public *Rejoin causes (per Mover). Any *Rejoin returned by
// the frontend is translated back to *kernel.Rejoin for the kernel.
func (a *kernelAdapter) Run(ctx context.Context, conn *connect.Client) error {
	base := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		var release context.CancelFunc
		base, release = context.WithDeadline(base, deadline)
		defer release()
	}
	front, cancel := context.WithCancelCause(base)
	end := func() { cancel(shown(context.Cause(ctx))) }
	if ctx.Err() != nil {
		end()
	}
	stop := context.AfterFunc(ctx, end)
	err := a.front.Run(front, conn)
	stop()
	cancel(nil)
	if again, ok := errors.AsType[*Rejoin](err); ok {
		return &kernel.Rejoin{Profile: again.Profile}
	}
	return err
}

// shown translates *kernel.Rejoin causes into *Rejoin for external frontends and passes other causes through unchanged.
func shown(cause error) error {
	if again, ok := errors.AsType[*kernel.Rejoin](cause); ok {
		return &Rejoin{Profile: again.Profile}
	}
	return cause
}

func (a *kernelAdapter) Seat(term *kernel.Terminal) {
	if seated, ok := a.front.(Seated); ok {
		seated.Seat(&localHost{term: term})
	}
}

func (a *kernelAdapter) Reached(reach kernel.Reach) {
	reacher, ok := a.front.(Reacher)
	if !ok {
		return
	}
	reacher.Reached(convertReach(reach))
}

func (a *kernelAdapter) Say(text string) {
	if sayer, ok := a.front.(Sayer); ok {
		sayer.Say(text)
		return
	}
	log.Warn().Msg(text)
}

func (a *kernelAdapter) Shed(all bool) {
	if shedder, ok := a.front.(Shedder); ok {
		shedder.Shed(all)
	}
}

func (a *kernelAdapter) Speak(language *lang.Language) {
	if speaker, ok := a.front.(Speaker); ok {
		speaker.Speak(language)
	}
}

func (a *kernelAdapter) Markdown() cli.Markdown {
	drawer, ok := a.front.(MarkdownDrawer)
	if !ok {
		return nil
	}
	return markdownAdapter{drawer: drawer}
}

func (a *kernelAdapter) Picker() sessionscli.Picker {
	picker, ok := a.front.(SessionPicker)
	if !ok {
		return nil
	}
	return pickerAdapter{picker: picker}
}

func (a *kernelAdapter) Locales() fs.FS {
	carrier, ok := a.front.(LocaleCarrier)
	if !ok {
		return nil
	}
	return carrier.Locales()
}

func (a *kernelAdapter) ClientInfo() kernel.ClientInfo {
	if id, ok := a.front.(Identifier); ok {
		info := id.ClientInfo()
		return kernel.ClientInfo{
			Name:            info.Name,
			Kind:            info.Kind,
			Version:         info.Version,
			DesktopLocal:    info.DesktopLocal,
			HandledRequests: slices.Clone(info.HandledRequests),
			ClientFeatures:  slices.Clone(info.ClientFeatures),
		}
	}
	return kernel.ClientInfo{}
}

func (a *kernelAdapter) Mover() func(profile string) {
	if mover, ok := a.front.(Mover); ok {
		return mover.Move
	}
	return nil
}

func (a *kernelAdapter) Consenter() func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
	consenter, ok := a.front.(Consenter)
	if !ok {
		return nil
	}
	return func(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
		return convertDecision(consenter.Consent(ctx, convertConsent(ask)))
	}
}

func (a *kernelAdapter) DoctorChecker() kernel.DoctorChecks {
	if checker, ok := a.front.(DoctorChecker); ok {
		return checker.DoctorChecks
	}
	return nil
}

func (a *kernelAdapter) StatusReporter() kernel.StatusSections {
	if reporter, ok := a.front.(StatusReporter); ok {
		return reporter.StatusSections
	}
	return nil
}

func convertReach(reach kernel.Reach) Reach {
	var move func(open []Open) error
	if reach.Move != nil {
		move = func(open []Open) error {
			converted := make([]kernel.Open, 0, len(open))
			for _, item := range open {
				converted = append(converted, kernel.Open{Profile: item.Profile, ID: item.ID})
			}
			return reach.Move(converted)
		}
	}
	return Reach{
		Profile: reach.Profile,
		Server:  reach.Server,
		Local:   reach.Local,
		Fell:    reach.Fell,
		Why:     reach.Why,
		Answers: reach.Answers,
		Move:    move,
	}
}

func convertConsent(ask client.DeviceConsent) DeviceConsent {
	return DeviceConsent{
		Profile: ask.Profile,
		Session: ask.Session,
		Tool:    ask.Tool,
		Summary: ask.Summary,
		Detail:  ask.Detail,
	}
}

func convertDecision(decision DeviceDecision) client.DeviceDecision {
	switch decision {
	case DeviceAllowOnce:
		return client.DeviceAllowOnce
	case DeviceAllowSession:
		return client.DeviceAllowSession
	default:
		return client.DeviceDeny
	}
}

type markdownAdapter struct {
	drawer MarkdownDrawer
}

func (m markdownAdapter) Styled(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string {
	return m.drawer.Markdown(ctx, conn, profile)
}

type pickerAdapter struct {
	picker SessionPicker
}

func (p pickerAdapter) Pick(console *cli.Console, sessions []*sessionsv1.Session,
	remove func(session *sessionsv1.Session) error) (string, bool) {
	return p.picker.PickSession(console.Context(), console.Attended(), sessions, remove)
}
