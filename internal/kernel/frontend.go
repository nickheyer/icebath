package kernel

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/server"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Frontend is a user-facing UI such as a terminal app that communicates with icebath through the kernel client.
// When nil, the program runs headless as a server or CLI.
type Frontend interface {
	// Run executes the frontend until exit. Returning *Rejoin requests reconnection for another profile.
	Run(ctx context.Context, conn *connect.Client) error
}

// Seated is an optional interface for frontends that need the kernel's Terminal handle before the first connection.
type Seated interface {
	Seat(terminal *Terminal)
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

// Mover is an optional interface for frontends that may take a switch to another profile's server themselves.
type Mover interface {
	// Mover returns the function that saves layout and exits Run with *Rejoin for a profile, or nil when the kernel cancels the run
	// context with *Rejoin instead.
	Mover() func(profile string)
}

// Speaker is an optional interface for frontends that localize UI text using the resolved language.
type Speaker interface {
	Speak(language *lang.Language)
}

// MarkdownDrawer is an optional interface for frontends that supply themed markdown rendering for CLI output.
type MarkdownDrawer interface {
	Markdown() cli.Markdown
}

// SessionPicker is an optional interface for frontends that supply an interactive session picker for CLI browse.
type SessionPicker interface {
	Picker() sessionscli.Picker
}

// Attacher is an optional interface for in-repo frontends that register host-side facets onto the composed Program before Start runs.
type Attacher interface {
	Attach(prog *Program)
}

// DoctorChecks plans and, unless planOnly, runs a window's own checks for one DoctorWindowService ask.
type DoctorChecks func(ctx context.Context, req *doctorv1.RunRequest, planOnly bool) (*doctorv1.ChecksResponse, []*doctorv1.Result, error)

// StatusSections builds a window's own status sections for one StatusWindowService ask.
type StatusSections func(ctx context.Context, req *statusv1.ReportRequest) (*statusv1.AnswerRequest, error)

// DoctorChecker is an optional interface for frontends that may answer doctor asks with checks only the window can run.
type DoctorChecker interface {
	// DoctorChecker returns the function that answers a doctor ask, or nil when the frontend has no checks.
	DoctorChecker() DoctorChecks
}

// StatusReporter is an optional interface for frontends that may answer status asks with sections only the window can build.
type StatusReporter interface {
	// StatusReporter returns the function that answers a status ask, or nil when the frontend has no sections.
	StatusReporter() StatusSections
}

// doctorChecks returns the function front answers doctor asks with, or nil.
func doctorChecks(front Frontend) DoctorChecks {
	if checker, ok := front.(DoctorChecker); ok {
		return checker.DoctorChecker()
	}
	return nil
}

// statusSections returns the function front answers status asks with, or nil.
func statusSections(front Frontend) StatusSections {
	if reporter, ok := front.(StatusReporter); ok {
		return reporter.StatusReporter()
	}
	return nil
}

// LocaleCarrier is an optional interface for frontends that bundle built-in translation catalogs for the languages registry.
type LocaleCarrier interface {
	Locales() fs.FS
}

// ClientInfo describes a frontend's identity and capabilities during declaration. Name, Kind, and
// Version follow harness.ClientInfo validation rules, and invalid values are clamped to the
// nearest valid value.
type ClientInfo struct {
	// Name is the frontend's own name, icebath when empty.
	Name string
	// Kind is desktop, webapp, tui, mobile, or cli, or empty when undeclared.
	Kind string
	// Version is the frontend's own version, this build's when empty.
	Version string
	// DesktopLocal declares that this frontend is a local desktop client on this machine.
	DesktopLocal bool
	// HandledRequests lists server-to-client request kinds this frontend handles.
	HandledRequests []string
	// ClientFeatures lists named client capabilities this frontend supports.
	ClientFeatures []string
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
	// Why says why the terminal uses the local server instead of the server at Fell: that server did not answer, or work under way
	// on the local server held the move. Empty when Fell is.
	Why string
	// Answers reports whether the fallback remote server is reachable again.
	Answers bool
	// Move switches the terminal to the remote server if open sessions allow it; nil when Fell is empty.
	Move func(open []Open) error
}

// Terminal exposes kernel connection and host helpers to a frontend.
type Terminal struct {
	window      *client.Window
	local       *connect.Client
	resumeToken string
	requestWait func() time.Duration
	reach       func() Reach
	backend     func(profile string) (string, error)
	setBackend  func(profile, address string) error
	checkSwitch func(ctx context.Context, profile, backend string) *server.Work
	needsRejoin func(ctx context.Context, profile string) bool
	shellEnv    func(profile string) []string
	computer    *computer
}

// DeviceMode returns whether this computer is offered to a server agent on another machine: off, ask, or always.
func (t *Terminal) DeviceMode() string {
	if t == nil || t.computer == nil {
		return client.DeviceOff
	}
	return t.computer.DeviceMode()
}

// SetDeviceMode switches how this computer is offered to a server agent on another machine, keeps the choice on this computer,
// and tells the server the window is connected to.
func (t *Terminal) SetDeviceMode(mode string) error {
	if t == nil || t.computer == nil {
		return errors.New("This window cannot offer its computer because it is not connected through an icebath terminal.")
	}
	return t.computer.SetDeviceMode(mode)
}

// Window returns the client window, which tracks profile switches made by the frontend.
func (t *Terminal) Window() *client.Window {
	if t == nil {
		return nil
	}
	return t.window
}

// LocalClient returns an in-process ConnectRPC client connected to this process's local server.
func (t *Terminal) LocalClient() *connect.Client {
	if t == nil {
		return nil
	}
	return t.local
}

// ResumeToken returns the OSC 7577 resume token claimed at process entry.
func (t *Terminal) ResumeToken() string {
	if t == nil {
		return ""
	}
	return t.resumeToken
}

// RequestWait returns the configured ConnectRPC request timeout.
func (t *Terminal) RequestWait() time.Duration {
	if t == nil || t.requestWait == nil {
		return 0
	}
	return t.requestWait()
}

// Reach returns the current server connection state.
func (t *Terminal) Reach() Reach {
	if t == nil || t.reach == nil {
		return Reach{}
	}
	return t.reach()
}

// Backend returns the saved remote server address for profile, or empty when the profile uses the local server.
func (t *Terminal) Backend(profile string) (string, error) {
	if t == nil || t.backend == nil {
		return "", nil
	}
	return t.backend(profile)
}

// SetBackend saves the remote server address for profile, or clears it to use the local server.
func (t *Terminal) SetBackend(profile, address string) error {
	if t == nil || t.setBackend == nil {
		return errors.New("This window cannot change profile server settings.")
	}
	return t.setBackend(profile, address)
}

// CheckSwitch returns the running work on this process's own server that blocks switching profile to backend, or nil when
// switching is allowed. An empty backend checks the server saved for the profile.
func (t *Terminal) CheckSwitch(ctx context.Context, profile, backend string) *server.Work {
	if t == nil || t.checkSwitch == nil {
		return nil
	}
	return t.checkSwitch(ctx, profile, backend)
}

// NeedsRejoin reports whether switching to profile requires reconnecting to a different server.
func (t *Terminal) NeedsRejoin(ctx context.Context, profile string) bool {
	if t == nil || t.needsRejoin == nil {
		return false
	}
	return t.needsRejoin(ctx, profile)
}

// ShellEnv returns environment variables for child shells so nested icebath commands target the same config and active profile.
func (t *Terminal) ShellEnv(profile string) []string {
	if t == nil || t.shellEnv == nil {
		return nil
	}
	return t.shellEnv(profile)
}

// clientInfo returns the connected frontend's declared identity, or zero values for default attribution.
func (p *Program) clientInfo() ClientInfo {
	if id, ok := p.front.(Identifier); ok {
		return id.ClientInfo()
	}
	return ClientInfo{}
}

// shed asks the frontend to release cached rendering memory if supported.
func (p *Program) shed(all bool) {
	if shedder, ok := p.front.(Shedder); ok {
		shedder.Shed(all)
	}
}

// say displays text in the frontend or logs it as a warning if unsupported.
func (p *Program) say(text string) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	if sayer, ok := p.front.(Sayer); ok {
		sayer.Say(text)
		return
	}
	log.Warn().Msg(text)
}

// remote reports whether the terminal uses a server on another machine, where this process cannot read profile settings.
func (p *Program) remote() bool {
	return p.st.Running() != "" && !p.attached.Load()
}

// reached updates the connection state under reachMu and notifies Reacher frontends in order.
func (p *Program) reached(change func(reach *Reach)) {
	p.reachMu.Lock()
	defer p.reachMu.Unlock()
	change(&p.reach)
	if reacher, ok := p.front.(Reacher); ok && p.reach.Profile != "" {
		reacher.Reached(p.reach)
	}
}

// currentReach returns a snapshot of the frontend's current server connection state.
func (p *Program) currentReach() Reach {
	p.reachMu.Lock()
	defer p.reachMu.Unlock()
	return p.reach
}

// move triggers a frontend reconnect for profile, or cancels the active run with *Rejoin.
func (p *Program) move(profile string) {
	if mover, ok := p.front.(Mover); ok {
		if move := mover.Mover(); move != nil {
			move(profile)
			return
		}
	}
	p.runMu.Lock()
	end := p.ending
	if end == nil {
		p.pendingMove = &Rejoin{Profile: profile}
	}
	p.runMu.Unlock()
	if end != nil {
		end(&Rejoin{Profile: profile})
	}
}

// run executes the frontend once and returns *Rejoin if interrupted by move.
func (p *Program) run(ctx context.Context, conn *connect.Client) error {
	ctx, end := context.WithCancelCause(ctx)
	p.runMu.Lock()
	if pending := p.pendingMove; pending != nil {
		p.pendingMove = nil
		p.runMu.Unlock()
		end(nil)
		return pending
	}
	p.ending = end
	p.runMu.Unlock()
	err := p.front.Run(ctx, conn)
	p.runMu.Lock()
	p.ending = nil
	p.runMu.Unlock()
	again, moved := context.Cause(ctx).(*Rejoin)
	end(nil)
	if _, ok := errors.AsType[*Rejoin](err); !ok && moved {
		return again
	}
	return err
}
