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

// Frontend is a program a user works in, for example a terminal app. It reaches icebath only through the client the kernel connects for
// it. A run with a nil Frontend still serves and runs commands.
type Frontend interface {
	// Runs the program on the connection until the user quits. A *Rejoin error asks the kernel to connect again for another profile and to
	// call Run once more with the new connection
	Run(ctx context.Context, conn *connect.Client) error
}

// Seated is a frontend that wants the kernel's handle for its terminal. Seat is called once, before the first connection is made.
type Seated interface {
	Seat(terminal *Terminal)
}

// Reacher is a frontend that follows where its connection goes. Reached is called after every change, from any goroutine, with the changes
// in order. It must return quickly.
type Reacher interface {
	Reached(reach Reach)
}

// Sayer is a frontend that can show a line to the user, at once or when it opens. The kernel gives it warnings and notes about a new
// connection.
type Sayer interface {
	Say(text string)
}

// Shedder is a frontend that can free memory it keeps for drawing. When all is false it frees only the part it can rebuild cheaply.
type Shedder interface {
	Shed(all bool)
}

// Mover is a frontend that can end its own run for a move to another profile's server, for example to save its layout first. Its Run then
// returns a *Rejoin for the profile. For a frontend without it, the kernel cancels the run's context with a *Rejoin cause.
type Mover interface {
	Move(profile string)
}

// Speaker is a frontend that draws its own texts in a language. Speak gives it the language the kernel resolved for the window.
type Speaker interface {
	Speak(language *lang.Language)
}

// Rejoin is the error a frontend's run ends with when the terminal must be connected again for a profile, because that profile uses another
// server.
type Rejoin struct {
	Profile string
}

func (r *Rejoin) Error() string {
	return "reconnecting for profile " + r.Profile
}

// Open is a session that a frontend shows in a window.
type Open struct {
	Profile string
	ID      string
}

// Reach says where a frontend's connection goes.
type Reach struct {
	// The profile this connection was made for
	Profile string
	// Address for the server the connection reaches, empty for this terminal's own server
	Server string
	// Address in the form a user reads for the profile's server, while the terminal stays on its own server because that server did not
	// answer or work was still running here. Empty at every other time
	Fell string
	// Whether that server answers again
	Answers bool
	// Moves the terminal to that server. It takes the sessions the frontend shows and returns the reason when the move can't happen. nil
	// while Fell is empty
	Move func(open []Open) error
}

// Terminal is the kernel's handle for the terminal a frontend runs in.
type Terminal struct {
	window   *client.Window
	getenv   func(profile, name string) string
	refuses  func(profile, backend, then string) string
	connects func(profile string) bool
}

// Window returns the window the terminal's requests go through. Its profile follows the profile the frontend switches it to.
func (t *Terminal) Window() *client.Window {
	return t.window
}

// Getenv reads an environment variable for work this terminal does itself, for example a sign-in's proxy. On this terminal's own server it
// reads the profile's value, where an empty profile means the window's profile. On another computer's server it reads this computer's value.
func (t *Terminal) Getenv(profile, name string) string {
	return t.getenv(profile, name)
}

// Refuses returns the reason the terminal can't move to the server a profile uses, and an empty text when it can. An empty backend means
// the server saved for the profile. The then argument words the action the user wanted, for example move, and the reason ends with it.
func (t *Terminal) Refuses(profile, backend, then string) string {
	return t.refuses(profile, backend, then)
}

// Connects reports whether a switch to the profile needs a connection to another server.
func (t *Terminal) Connects(profile string) bool {
	return t.connects(profile)
}

// Asks the frontend to free its drawing memory, when it has that ability
func (p *Program) shed(all bool) {
	if shedder, ok := p.front.(Shedder); ok {
		shedder.Shed(all)
	}
}

// Shows a line in the frontend. A frontend that can't show lines gets it in the log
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

// Changes where the frontend's connection goes and passes the new state to the frontend. A frontend hears nothing before the first
// connection is made. The lock stays closed during the call, so the frontend gets every state in the order it was set
func (p *Program) reached(change func(reach *Reach)) {
	p.reachMu.Lock()
	defer p.reachMu.Unlock()
	change(&p.reach)
	if reacher, ok := p.front.(Reacher); ok && p.reach.Profile != "" {
		reacher.Reached(p.reach)
	}
}

// Ends the frontend's run so the kernel connects again for the profile. It does nothing while no run is active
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

// Runs the frontend once on the connection. A move asked during the run ends it with a *Rejoin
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
