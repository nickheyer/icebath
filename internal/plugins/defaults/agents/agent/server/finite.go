package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// turnFlags are the single-turn flags of a client send. They belong to the turn the send starts, never to the session, so a turn
// another client sends meanwhile neither inherits them nor clears them, and they are committed with the admission so a turn resumed
// after a restart runs under the same ones.
type turnFlags struct {
	// sent marks a client send, whose flags bind its turn. A turn no client sent keeps the session's single-query state.
	sent bool
	// finite marks a single query nobody comes back to: prompts are not shown and background work stays within the turn.
	finite bool
	// unattended approves every prompt of the turn, as a command-line run nobody watches does. It needs finite.
	unattended bool
	// launched marks a single query an icebath turn started, not a person, which lowers the trust its prompts get.
	launched bool
}

// flagsKey is the admission payload key holding a client send's turn flags.
const flagsKey = "turn_flags"

// payload returns the admission payload value of f, or nil for a turn no client sent.
func (f turnFlags) payload() map[string]any {
	if !f.sent {
		return nil
	}
	return map[string]any{"finite": f.finite, "unattended": f.unattended, "launched": f.launched}
}

// flagsIn reads the turn flags committed with an admission payload.
func flagsIn(payload *jsonx.Object) turnFlags {
	stored, ok := payload.Value(flagsKey).(*jsonx.Object)
	if !ok {
		return turnFlags{}
	}
	f := turnFlags{sent: true}
	f.finite, _ = stored.Value("finite").(bool)
	f.launched, _ = stored.Value("launched").(bool)
	// An unattended turn is a finite one; a payload that says otherwise approves nothing.
	unattended, _ := stored.Value("unattended").(bool)
	f.unattended = unattended && f.finite
	return f
}

// bindFlags applies the turn flags of the turn starting now. A client send sets the session's single-query state for its turn; any
// other turn keeps it, so the work a single query started still runs as part of it. No turn but an unattended send approves its
// prompts. Requires r.mu.
func (r *run) bindFlags(f turnFlags) {
	if f.sent {
		r.finite.Store(f.finite)
		r.launched.Store(f.launched)
	}
	r.unattended.Store(f.sent && f.unattended)
}

// unattending returns settings with the prompts of a single-query turn approved while the turn runs unattended, as a command-line
// run nobody watches approves them. The floor rules and the user's deny rules still refuse what they refuse.
func (r *run) unattending(settings *config.Config) *config.Config {
	return approving(settings, r.unattended.Load())
}

// approving returns settings with single-query prompts approved when on, and settings unchanged otherwise.
func approving(settings *config.Config, on bool) *config.Config {
	if !on || settings == nil {
		return settings
	}
	return settings.With(&config.Layer{Values: map[string]any{approvalsconfig.SingleQueryMode: approvalsconfig.Allow}})
}

// consenting returns the single-query state a command a client sent runs its prompts under: the send's own flags, or for any other
// command the state of the session's last turn.
func (r *run) consenting(f turnFlags, settings *config.Config) (finite, launched bool, approved *config.Config) {
	if !f.sent {
		return r.finite.Load(), r.launched.Load(), settings
	}
	return f.finite, f.launched, approving(settings, f.unattended)
}

// cliSurface reports whether surface is a command-line client's: a single query or a one-shot run.
func cliSurface(surface string) bool {
	surface = strings.ToLower(strings.TrimSpace(surface))
	return surface == querySource || surface == oneshotSource
}

// sendFlags validates the single-turn flags of a send to r and returns them. Only a finite send may be unattended or launched. An
// unattended turn approves every prompt, so it is allowed only to this machine's own client (this process, or a connection that
// redeemed a ticket from the private control channel for this account, never the server password a dashboard or another machine
// signs in with, nor a ticket minted for a signed-in person) sending as a command line to a command-line session it holds, never
// to a session a window, an editor or a chat app shows others. The gate already made the sender the session's holder.
func (s *service) sendFlags(ctx context.Context, r *run, request *agentv1.SendRequest) (turnFlags, error) {
	f := turnFlags{sent: true, finite: request.GetFinite(), unattended: request.GetUnattended(), launched: request.GetLaunched()}
	switch {
	case f.unattended && !f.finite:
		return f, connect.NewError(connect.CodeInvalidArgument, "Only a single-query message can run without asking. Mark it finite or "+
			"leave unattended out.")
	case f.launched && !f.finite:
		return f, connect.NewError(connect.CodeInvalidArgument, "Only a single-query message can say an icebath turn started it. Mark it "+
			"finite or leave launched out.")
	case !f.unattended:
		return f, nil
	}
	if !nativeOwner(ctx) {
		return f, connect.NewError(connect.CodePermissionDenied, "Only a client on the server's own machine can run a turn without asking. "+
			"Send the message without unattended.")
	}
	if !cliSurface(request.GetSurface()) {
		return f, connect.NewError(connect.CodePermissionDenied, "Only a command-line client can run a turn without asking. Send the "+
			"message without unattended.")
	}
	r.mu.Lock()
	surface := r.surface
	r.mu.Unlock()
	if cliSurface(surface) {
		return f, nil
	}
	// A session made for this command that no client has taken up yet is the command line's own, whatever label its maker gave it.
	store, err := s.agent.store()
	if err != nil {
		return f, err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return f, err
	}
	if strings.TrimSpace(session.GetSurface()) == "" && session.GetMessages() == 0 {
		return f, nil
	}
	return f, connect.NewError(connect.CodePermissionDenied, "Only a command-line session can run a turn without asking, and this one "+
		"is shown in "+surfaceName(surface)+". Send the message without unattended.")
}

// nativeOwner reports whether the request comes from this machine's own account: this process, or a connection that redeemed an
// interactive ticket from the private control channel for itself rather than for a person a web front end signed in.
func nativeOwner(ctx context.Context) bool {
	if server.Own(ctx) {
		return true
	}
	grant, ticketed := server.Granted(ctx)
	return ticketed && grant.Purpose == server.PurposeInteractive && !strings.HasPrefix(grant.Subject, server.LoginSubjectPrefix)
}

// surfaceName names a session surface for a refusal, or says that none is known.
func surfaceName(surface string) string {
	if surface = strings.TrimSpace(surface); surface != "" {
		return surface
	}
	return "an unknown client"
}

// finiteClarifyNotice tells the model of a single-query turn that nobody is there to answer its question.
const finiteClarifyNotice = "Single-query mode: no user is available to answer. Pick the best choices using your own judgment, or " +
	"make the most reasonable assumption you can, and continue."

// finiteClarify is the answer to a question a single-query turn asks: nobody would see it, so it is never shown and the model goes on.
func finiteClarify() tools.Reply {
	return tools.Reply{Answers: map[string][]string{}, Outcome: tools.Undelivered, Notice: finiteClarifyNotice}
}
