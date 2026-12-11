package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Outcomes of a slash command run for a client.
const (
	commandRan     = "ran"
	commandFailed  = "failed"
	commandBlocked = "blocked"
	commandUnknown = "unknown"
)

// commandOutcome collects what a slash command came to when its caller wants the answer returned instead of posted to the session.
type commandOutcome struct {
	outcome, command, argument, output string
}

// ran records that command ran with argument and said note, or failed with note as the explanation.
func (o *commandOutcome) ran(command, argument, note string, failed bool) {
	o.outcome, o.command, o.argument, o.output = commandRan, command, argument, note
	if failed {
		// The mark that sets a refusal apart in a notice is not part of the answer.
		o.outcome, o.output = commandFailed, strings.TrimPrefix(note, refusedMark)
	}
}

// blocked records that a pre_command hook stopped or handled command, with the hook's note.
func (o *commandOutcome) blocked(command, argument, note string) {
	o.outcome, o.command, o.argument, o.output = commandBlocked, command, argument, note
}

// unknown records that the line named no command, with the suggestion of the nearest ones.
func (o *commandOutcome) unknown(note string) {
	o.outcome, o.output = commandUnknown, note
}

// Command runs line as one slash command of session id and returns what it came to. Nothing of the answer is posted to the session
// as a notice: the caller shows it. A line that is not a command is refused, so text meant for the model is never swallowed.
func (a *Agent) Command(ctx context.Context, r *run, line string, known []string, surface string) (*agentv1.CommandResponse, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The command is empty. Send a command such as /status.")
	}
	if !strings.HasPrefix(line, "/") {
		line = "/" + line
	}
	if !a.commandLine(r, line) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "That is not a slash command. Send text for the model as a message instead.")
	}
	r.mu.Lock()
	before := r.seq
	r.mu.Unlock()
	outcome := &commandOutcome{}
	err := a.wrote(ctx, r.sessionID(), writing{text: line, known: known, surface: surface, outcome: outcome, byline: byline{author: tools.AuthorOf(ctx)}})
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	queued := r.seq != before
	r.mu.Unlock()
	return &agentv1.CommandResponse{Outcome: outcome.outcome, Command: outcome.command, Argument: outcome.argument, Output: outcome.output,
		Queued: queued, Released: a.here(r.sessionID()) != r, Renewed: r.renewedTo()}, nil
}
