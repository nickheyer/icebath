package app

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// Liner runs user commands typed after a prefix mark in a chat window and persists their output in the session.
type Liner struct {
	// Mark is the prefix that routes an input line to this liner.
	Mark string
	// Hint returns placeholder text for the empty prompt when Mark is active.
	Hint func(env *cards.Env) string
	// Run starts executing the command asynchronously and invokes told on output updates and completion, returning a stop function.
	Run func(ctx context.Context, run Run, told func(ran Ran)) (stop func())
	// Kept returns previously executed lines for a session in chronological order.
	Kept func(ctx context.Context, session, profile string) ([]Ran, error)
	// Shown renders a command execution as a collapsible block, displaying the stop key while running.
	Shown func(ran Ran, width int, t theme.Theme, stop string) *Shown
}

// Run describes a command line to execute and its window context.
type Run struct {
	// Session and Profile identify the window's session (empty if not yet created) and profile.
	Session, Profile string
	// Folder is the working directory used before a session exists.
	Folder string
	Line   string
	// Shell is the path to the user's shell.
	Shell string
}

// Ran holds the state and output of an executing or completed command line.
type Ran struct {
	Time   time.Time
	Line   string
	Output string
	// Cut reports whether earlier output was truncated.
	Cut  bool
	Done bool
	Code int
	// Stopped reports whether the user canceled the command.
	Stopped bool
	// Error describes why the command failed to start, or is empty if it ran.
	Error string
	// Folder is the working directory reported by the server.
	Folder string
}

// Lines is implemented by registrants that handle prefixed command lines.
type Lines interface {
	Lines(conn *connect.Client) []Liner
}

// Lines collects all liners from registered providers using conn.
func (r *Registry) Lines(conn *connect.Client) []Liner {
	var out []Liner
	for _, registrant := range r.registrants {
		if lines, ok := registrant.(Lines); ok {
			out = append(out, lines.Lines(conn)...)
		}
	}
	return out
}
