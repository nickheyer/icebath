// Package harness exposes the public frontend contract and entry points for running the headless icebath core with a custom UI.
package harness

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Frontend is a user-facing UI such as a terminal or desktop app that communicates with icebath through the ConnectRPC client.
// When nil, icebath runs headless as a server or CLI.
type Frontend interface {
	// Run executes the frontend until exit. Returning *Rejoin requests reconnection for another profile.
	Run(ctx context.Context, conn *connect.Client) error
}

// Seated is an optional interface for frontends that need the Host handle before the first connection.
type Seated interface {
	Seat(host *Host)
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

// MarkdownDrawer is an optional interface for frontends that supply themed markdown rendering for CLI output.
type MarkdownDrawer interface {
	Markdown(ctx context.Context, conn *connect.Client, profile string) func(markdown string, width int) string
}

// SessionPicker is an optional interface for frontends that supply an interactive session picker for CLI browse.
type SessionPicker interface {
	PickSession(ctx context.Context, attended bool, sessions []*sessionsv1.Session,
		remove func(session *sessionsv1.Session) error) (string, bool)
}

// ClientInfo describes a frontend's identity during capability declaration. The server displays windows under this label,
// without granting extra privileges. Invalid fields are normalized instead of rejected (names are lowercased with invalid
// character runs collapsed to "-") and logged as warnings so windows still receive server prompts and approvals.
type ClientInfo struct {
	// Name is the frontend's own name: 1 to 64 characters of a-z, 0-9, ".", "_" and "-" that start with a letter or a digit, matching
	// ^[a-z0-9][a-z0-9._-]{0,63}$. Empty declares icebath.
	Name string
	// Kind is one of desktop, webapp, tui, cli, and mobile. Another kind up to 32 characters is accepted and left off the label.
	// Empty leaves the kind unset for a window; non-window CLI calls always declare cli.
	Kind string
	// Version is the frontend's own version: 1 to 64 printable ASCII characters without spaces. Empty declares the version of the
	// icebath build the frontend runs on.
	Version string
	// DesktopLocal declares a desktop app on the same machine as the server
	DesktopLocal bool
}

// Identifier is an optional interface for frontends that declare a custom client identity or local desktop presence.
type Identifier interface {
	ClientInfo() ClientInfo
}

// Rejoin signals that the frontend must reconnect to another server for Profile.
type Rejoin struct {
	Profile string
}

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
	// Fell is the configured remote server address while temporarily falling back to the local server; empty otherwise.
	Fell string
	// Answers reports whether the fallback remote server is reachable again.
	Answers bool
	// Move switches the frontend to the remote server if open sessions allow it; nil when Fell is empty.
	Move func(open []Open) error
}

// DeviceConsent describes one tool action a remote server wants to run on this computer.
type DeviceConsent struct {
	Profile, Session      string
	Tool, Summary, Detail string
}

// DeviceDecision is the user's answer to a DeviceConsent prompt.
type DeviceDecision int

const (
	// DeviceDeny refuses the tool call.
	DeviceDeny DeviceDecision = iota
	// DeviceAllowOnce allows this one tool call.
	DeviceAllowOnce
	// DeviceAllowSession allows this and later calls of the same session until the grant expires or the mode changes.
	DeviceAllowSession
)

// ConnectionState exposes the client's active server attachment and profile server settings.
type ConnectionState interface {
	Profile() string
	Running() string
	Local() bool
	Unreached() string
	Backend(profile string) (string, error)
	SetBackend(profile, address string) error
}

// Host exposes harness connection, profile, device, and environment helpers to a Frontend.
type Host struct {
	term *kernel.Terminal
}

// WindowID returns the stable identifier for this frontend window.
func (h *Host) WindowID() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.ID()
	}
	return ""
}

// Profile returns the active profile tracked by this window.
func (h *Host) Profile() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.Profile()
	}
	return ""
}

// UseProfile switches the active profile tracked by this window.
func (h *Host) UseProfile(profile string) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Use(profile)
	}
}

// Language returns the active UI language ID tracked by this window.
func (h *Host) Language() string {
	if h == nil || h.term == nil {
		return ""
	}
	if w := h.term.Window(); w != nil {
		return w.Language()
	}
	return ""
}

// SetLanguage sets the UI/response language ID for subsequent window requests.
func (h *Host) SetLanguage(id string) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Speak(id)
	}
}

// Waits configures the RPC timeout and optional retry prompt callback on this window.
func (h *Host) Waits(wait func() time.Duration, ask func(*calls.TimedOut) bool) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Waits(wait, ask)
	}
}

// Restarting registers a callback notified once when a request is delayed because the server is restarting.
func (h *Host) Restarting(say func()) {
	if h == nil || h.term == nil {
		return
	}
	if w := h.term.Window(); w != nil {
		w.Restarting(say)
	}
}

// Settle synchronizes window state with the connected server.
func (h *Host) Settle(ctx context.Context, conn *connect.Client) error {
	if h == nil || h.term == nil {
		return nil
	}
	if w := h.term.Window(); w != nil {
		return w.Settle(ctx, conn)
	}
	return nil
}

// DeviceMode returns whether this computer is offered to a remote server's agent: off, ask, or always.
func (h *Host) DeviceMode() string {
	if h == nil || h.term == nil {
		return client.DeviceOff
	}
	return h.term.DeviceMode()
}

// SetDeviceMode updates how this computer is offered to a remote server's agent.
func (h *Host) SetDeviceMode(mode string) error {
	if h == nil || h.term == nil {
		return errors.New("This window is not attached to a harness host.")
	}
	return h.term.SetDeviceMode(mode)
}

// State returns the client's active server attachment and profile server settings.
func (h *Host) State() ConnectionState {
	if h == nil || h.term == nil {
		return nil
	}
	return h.term.State()
}

// Local returns an in-process ConnectRPC client connected to this process's local server.
func (h *Host) Local() *connect.Client {
	if h == nil || h.term == nil {
		return nil
	}
	return h.term.Local()
}

// Dir returns the active icebath settings directory.
func (h *Host) Dir() string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.Dir()
}

// ProfileDir returns the directory for the named profile (or the active profile when empty).
func (h *Host) ProfileDir(name string) string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.ProfileDir(name)
}

// DefaultProfile returns the default profile name for this process.
func (h *Host) DefaultProfile() string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.DefaultProfile()
}

// RequestWait returns the configured ConnectRPC request timeout.
func (h *Host) RequestWait() time.Duration {
	if h == nil || h.term == nil {
		return 0
	}
	return h.term.RequestWait()
}

// ShellEnv returns environment variables for child shells so nested icebath commands target the same config and active profile.
func (h *Host) ShellEnv(profile string) []string {
	if h == nil || h.term == nil {
		return nil
	}
	return h.term.ShellEnv(profile)
}

// Getenv reads an environment variable for local operations, using the profile value locally and the host value when connected remotely.
func (h *Host) Getenv(profile, name string) string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.Getenv(profile, name)
}

// Refuses returns a non-empty reason if switching to the profile's server is blocked, ending with the requested action verb.
func (h *Host) Refuses(profile, backend, then string) string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.Refuses(profile, backend, then)
}

// Connects reports whether switching to profile requires connecting to a different server.
func (h *Host) Connects(profile string) bool {
	if h == nil || h.term == nil {
		return false
	}
	return h.term.Connects(profile)
}

// ResumeToken returns the OSC 7577 resume token claimed at process startup before child processes were spawned.
func (h *Host) ResumeToken() string {
	if h == nil || h.term == nil {
		return ""
	}
	return h.term.ResumeToken()
}

// adapt wraps a public Frontend in a kernel.Frontend while preserving optional interface discovery for Mover and Consenter.
func adapt(front Frontend) kernel.Frontend {
	if front == nil {
		return nil
	}
	base := kernelAdapter{front: front}
	mover, hasMover := front.(Mover)
	consenter, hasConsenter := front.(Consenter)
	switch {
	case hasMover && hasConsenter:
		return &moverConsenterAdapter{kernelAdapter: base, mover: mover, consenter: consenter}
	case hasMover:
		return &moverAdapter{kernelAdapter: base, mover: mover}
	case hasConsenter:
		return &consenterAdapter{kernelAdapter: base, consenter: consenter}
	default:
		return &base
	}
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
		seated.Seat(&Host{term: term})
	}
}

func (a *kernelAdapter) Reached(reach kernel.Reach) {
	reacher, ok := a.front.(Reacher)
	if !ok {
		return
	}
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
	reacher.Reached(Reach{
		Profile: reach.Profile,
		Server:  reach.Server,
		Local:   reach.Local,
		Fell:    reach.Fell,
		Answers: reach.Answers,
		Move:    move,
	})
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

func (a *kernelAdapter) ClientInfo() kernel.ClientInfo {
	if id, ok := a.front.(Identifier); ok {
		info := id.ClientInfo()
		return kernel.ClientInfo{Name: info.Name, Kind: info.Kind, Version: info.Version, DesktopLocal: info.DesktopLocal}
	}
	return kernel.ClientInfo{}
}

type moverAdapter struct {
	kernelAdapter
	mover Mover
}

func (a *moverAdapter) Move(profile string) {
	a.mover.Move(profile)
}

type consenterAdapter struct {
	kernelAdapter
	consenter Consenter
}

func (a *consenterAdapter) Consent(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
	return convertDecision(a.consenter.Consent(ctx, convertConsent(ask)))
}

type moverConsenterAdapter struct {
	kernelAdapter
	mover     Mover
	consenter Consenter
}

func (a *moverConsenterAdapter) Move(profile string) {
	a.mover.Move(profile)
}

func (a *moverConsenterAdapter) Consent(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
	return convertDecision(a.consenter.Consent(ctx, convertConsent(ask)))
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
