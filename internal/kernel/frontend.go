package kernel

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/client"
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
	window   *client.Window
	getenv   func(profile, name string) string
	refuses  func(profile, backend, then string) string
	connects func(profile string) bool
	computer *computer
}

// DeviceMode returns whether this computer is offered to the agent of a server on another machine: off, ask or always.
func (t *Terminal) DeviceMode() string {
	if t.computer == nil {
		return client.DeviceOff
	}
	return t.computer.DeviceMode()
}

// SetDeviceMode switches how this computer is offered to the agent of a server on another machine, keeps the choice on this computer
// and tells the server the window is connected to.
func (t *Terminal) SetDeviceMode(mode string) error {
	if t.computer == nil {
		return errors.New("This window cannot offer its computer: it is not connected through icebath's own terminal.")
	}
	return t.computer.SetDeviceMode(mode)
}

// Window returns the client window, which tracks profile switches made by the frontend.
func (t *Terminal) Window() *client.Window {
	return t.window
}

// Getenv reads an environment variable for local operations, using the profile value locally (or window profile when empty) and the host
// value when connected remotely.
func (t *Terminal) Getenv(profile, name string) string {
	return t.getenv(profile, name)
}

// Refuses returns a non-empty reason if switching to the profile's server is blocked, ending with the requested action verb. An empty
// backend checks the saved server for the profile.
func (t *Terminal) Refuses(profile, backend, then string) string {
	return t.refuses(profile, backend, then)
}

// Connects reports whether switching to profile requires connecting to a different server.
func (t *Terminal) Connects(profile string) bool {
	return t.connects(profile)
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

// reached updates the connection state under reachMu and notifies Reacher frontends in order.
// remote reports whether the terminal uses a server on another machine, whose profile settings this process cannot read.
func (p *Program) remote() bool {
	return p.st.Running() != "" && !p.attached.Load()
}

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
	p.runMu.Unlock()
	if end != nil {
		end(&Rejoin{Profile: profile})
	}
}

// run executes the frontend once and returns *Rejoin if interrupted by move.
func (p *Program) run(ctx context.Context, conn *connect.Client) error {
	ctx, end := context.WithCancelCause(ctx)
	p.runMu.Lock()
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
