package kernel

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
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

// Mover is an optional interface for frontends that can save layout and exit with *Rejoin when switching profiles. Otherwise the kernel
// cancels the run context with *Rejoin.
type Mover interface {
	Move(profile string)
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

// ClientInfo describes a frontend's identity during capability declaration. Name, Kind, and
// Version follow harness.ClientInfo validation rules, and invalid values are clamped to the
// nearest valid value.
type ClientInfo struct {
	// Name is the frontend's own name, icebath when empty
	Name string
	// Kind is desktop, webapp, tui, mobile, or cli, or empty when undeclared
	Kind string
	// Version is the frontend's own version, this build's when empty
	Version      string
	DesktopLocal bool
}

// Identifier is an optional interface for frontends that declare a custom client identity or local desktop presence.
type Identifier interface {
	ClientInfo() ClientInfo
}

// ConnectionState exposes the client's active server attachment and profile server settings.
type ConnectionState interface {
	Profile() string
	Running() string
	Local() bool
	Unreached() string
	Backend(profile string) (string, error)
	SetBackend(profile, address string) error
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
	// Move switches the terminal to the remote server if open sessions allow it; nil when Fell is empty.
	Move func(open []Open) error
}

// Terminal exposes kernel connection and environment helpers to a frontend.
type Terminal struct {
	window         *client.Window
	state          ConnectionState
	local          *connect.Client
	dir            string
	resumeToken    string
	profileDir     func(name string) string
	defaultProfile func() string
	requestWait    func() time.Duration
	shellEnv       func(profile string) []string
	getenv         func(profile, name string) string
	refuses        func(profile, backend, then string) string
	connects       func(profile string) bool
	computer       *computer
}

// DeviceMode returns whether this computer is offered to the agent of a server on another machine: off, ask or always.
func (t *Terminal) DeviceMode() string {
	if t == nil || t.computer == nil {
		return client.DeviceOff
	}
	return t.computer.DeviceMode()
}

// SetDeviceMode switches how this computer is offered to the agent of a server on another machine, keeps the choice on this computer
// and tells the server the window is connected to.
func (t *Terminal) SetDeviceMode(mode string) error {
	if t == nil || t.computer == nil {
		return errors.New("This window cannot offer its computer: it is not connected through icebath's own terminal.")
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

// State returns the client's active server attachment and profile server settings.
func (t *Terminal) State() ConnectionState {
	if t == nil {
		return nil
	}
	return t.state
}

// Local returns an in-process ConnectRPC client connected to this process's local server.
func (t *Terminal) Local() *connect.Client {
	if t == nil {
		return nil
	}
	return t.local
}

// Dir returns the active icebath settings directory.
func (t *Terminal) Dir() string {
	if t == nil {
		return ""
	}
	return t.dir
}

// ResumeToken returns the OSC 7577 resume token claimed at process entry.
func (t *Terminal) ResumeToken() string {
	if t == nil {
		return ""
	}
	return t.resumeToken
}

// ProfileDir returns the directory for the named profile (or the active profile when empty).
func (t *Terminal) ProfileDir(name string) string {
	if t == nil || t.profileDir == nil {
		return ""
	}
	return t.profileDir(name)
}

// DefaultProfile returns the default profile name for this process.
func (t *Terminal) DefaultProfile() string {
	if t == nil || t.defaultProfile == nil {
		return ""
	}
	return t.defaultProfile()
}

// RequestWait returns the configured ConnectRPC request timeout.
func (t *Terminal) RequestWait() time.Duration {
	if t == nil || t.requestWait == nil {
		return 0
	}
	return t.requestWait()
}

// ShellEnv returns environment variables for child shells so nested icebath commands target the same config and active profile.
func (t *Terminal) ShellEnv(profile string) []string {
	if t == nil || t.shellEnv == nil {
		return nil
	}
	return t.shellEnv(profile)
}

// Getenv reads an environment variable for local operations, using the profile value locally (or window profile when empty) and the host
// value when connected remotely.
func (t *Terminal) Getenv(profile, name string) string {
	if t == nil || t.getenv == nil {
		return ""
	}
	return t.getenv(profile, name)
}

// Refuses returns a non-empty reason if switching to the profile's server is blocked, ending with the requested action verb. An empty
// backend checks the saved server for the profile.
func (t *Terminal) Refuses(profile, backend, then string) string {
	if t == nil || t.refuses == nil {
		return ""
	}
	return t.refuses(profile, backend, then)
}

// Connects reports whether switching to profile requires connecting to a different server.
func (t *Terminal) Connects(profile string) bool {
	if t == nil || t.connects == nil {
		return false
	}
	return t.connects(profile)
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

// move triggers a frontend reconnect for profile, or cancels the active run with *Rejoin.
func (p *Program) move(profile string) {
	if mover, ok := p.front.(Mover); ok {
		mover.Move(profile)
		return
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
