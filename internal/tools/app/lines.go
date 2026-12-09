package app

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Liner runs a line that the user types in a window after the liner's mark. The window shows the line output while it arrives, and the
// session keeps the output.
type Liner struct {
	// Mark is the prefix that sends a line to this liner
	Mark string
	// Hint returns the empty prompt's text for the mark, such as the shell that runs the line. An empty string shows nothing.
	Hint func(env *cards.Env) string
	// Run starts the line for a window and calls told off the UI loop with each change to the output and the exit state until the line
	// ends. The returned stop function ends the line. A line that prints fast calls told just as often, and each call carries the full
	// output so far, so a window applies only the newest call, at most once a frame
	Run func(ctx context.Context, run Run, told func(ran Ran)) (stop func())
	// Kept returns the lines that ran earlier in a session, oldest first
	Kept func(ctx context.Context, session, profile string) ([]Ran, error)
	// Shown returns the window view for a line: rows under a head that folds them. stop is the key that stops a running line, and the
	// rows show that key while the line runs
	Shown func(ran Ran, width int, t theme.Theme, stop string) *Shown
}

// Run is a line to run, with its target window.
type Run struct {
	// Session and Profile are the window's session, empty before the window has a session, and its profile.
	Session, Profile string
	// Folder is the working folder for a window that does not have a session yet.
	Folder string
	Line   string
	// Shell is the path to the user's shell
	Shell string
}

// Ran is a line that ran or is running, with its output so far.
type Ran struct {
	Time   time.Time
	Line   string
	Output string
	// Cut reports whether the output keeps only its end
	Cut  bool
	Done bool
	Code int
	// Stopped reports whether the user stopped the line
	Stopped bool
	// Error explains why the line could not run. It is empty when the line ran
	Error string
	// Folder is the folder where the line ran, set once the server reports it
	Folder string
}

// Lines is the interface for a registrant that runs lines that the user types in a window. A registrant implements Lines to add its
// liners.
type Lines interface {
	Lines(conn *connect.Client) []Liner
}

// Lines returns the liners from every registrant that runs lines. Each liner reaches its runner through conn.
func (r *Registry) Lines(conn *connect.Client) []Liner {
	var out []Liner
	for _, registrant := range r.registrants {
		if lines, ok := registrant.(Lines); ok {
			out = append(out, lines.Lines(conn)...)
		}
	}
	return out
}
