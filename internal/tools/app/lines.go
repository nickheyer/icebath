package app

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// What runs a line a user types in a window after a mark of its own: what it prints is shown in the window as it comes, and kept with the
// session
type Liner struct {
	// Mark the line starts with
	Mark string
	// Hint returns the empty prompt's text for the mark, such as the shell that runs the line. An empty string shows nothing.
	Hint func(env *cards.Env) string
	// Starts the line for a window, telling each change of what it printed and how it ended to told, off the UI loop, until it ends; stop
	// ends it. A line that prints fast tells as fast, and each telling holds all it printed so far, so a window takes in the newest at most
	// once a frame
	Run func(ctx context.Context, run Run, told func(ran Ran)) (stop func())
	// Lines run in a session before, oldest first
	Kept func(ctx context.Context, session, profile string) ([]Ran, error)
	// What a window shows of a line, as rows under a head that folds them, naming the key that stops a line still running
	Shown func(ran Ran, width int, t theme.Theme, stop string) *Shown
}

// Run is a line to run, with its target window.
type Run struct {
	// Session and Profile are the window's session, empty before the window has a session, and its profile.
	Session, Profile string
	// Folder is the working folder for a window that does not have a session yet.
	Folder string
	Line   string
	// The user's shell, as this app knows it
	Shell string
}

// A line run, or running, and what it printed so far
type Ran struct {
	Time   time.Time
	Line   string
	Output string
	// Only the end of the output was kept
	Cut  bool
	Done bool
	Code int
	// The user stopped it
	Stopped bool
	// Why it could not run, empty when it ran
	Error string
	// Folder it ran in, once the server said it
	Folder string
}

// Registrant that runs lines a user types in a window. A registrant that does says so by having this too
type Lines interface {
	Lines(conn *connect.Client) []Liner
}

// Liners of every registrant that runs lines, reaching what runs them through the connection
func (r *Registry) Lines(conn *connect.Client) []Liner {
	var out []Liner
	for _, registrant := range r.registrants {
		if lines, ok := registrant.(Lines); ok {
			out = append(out, lines.Lines(conn)...)
		}
	}
	return out
}
