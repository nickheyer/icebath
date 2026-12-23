package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// turnFlags are the single-turn flags of a client send. They belong to the turn the send starts, never to the session, so a turn
// another client sends meanwhile neither inherits them nor clears them, and they are committed with the admission so a turn resumed
// after a restart runs under the same ones.
type turnFlags struct {
	// sent marks a client send, whose flags bind its turn. A turn no client sent keeps the session's single-answer state.
	sent bool
	// finite marks a single answer nobody comes back to: prompts are not shown and background work stays within the turn.
	finite bool
	// unattended approves every prompt of the turn, as a run nobody watches does. Only the message AgentService.Run sends has it, and it
	// needs finite.
	unattended bool
	// launched marks a single answer an icebath turn started, not a person, which lowers the trust its prompts get.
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
	// An unattended turn is a finite one, and a payload that says otherwise approves nothing.
	unattended, _ := stored.Value("unattended").(bool)
	f.unattended = unattended && f.finite
	return f
}

// bindFlags applies the turn flags of the turn starting now. A client send sets the session's single-answer state for its turn, and any
// other turn keeps it, so the work a single answer started still runs as part of it. No turn but an unattended run approves its
// prompts. Requires r.mu.
func (r *run) bindFlags(f turnFlags) {
	if f.sent {
		r.finite.Store(f.finite)
		r.launched.Store(f.launched)
	}
	r.unattended.Store(f.sent && f.unattended)
}

// unattending returns settings with the prompts of a single-answer turn approved while the turn runs unattended, as a run nobody watches
// approves them. The floor rules and the user's deny rules still refuse what they refuse.
func (r *run) unattending(settings *config.Config) *config.Config {
	return approving(settings, r.unattended.Load())
}

// approving returns settings with single-answer prompts approved when on, and settings unchanged otherwise.
func approving(settings *config.Config, on bool) *config.Config {
	if !on || settings == nil {
		return settings
	}
	return settings.With(&config.Layer{Values: map[string]any{approvalsconfig.SingleQueryMode: approvalsconfig.Allow}})
}

// consenting returns the single-answer state a command a client sent runs its prompts under: the send's own flags, or for any other
// command the state of the session's last turn.
func (r *run) consenting(f turnFlags, settings *config.Config) (finite, launched bool, approved *config.Config) {
	if !f.sent {
		return r.finite.Load(), r.launched.Load(), settings
	}
	return f.finite, f.launched, approving(settings, f.unattended)
}

// singleSurface reports whether a session surface is one made for single answers: a client that asks one question and exits, or a
// single answer nobody follows once it is sent.
func singleSurface(on string) bool {
	on = strings.ToLower(strings.TrimSpace(on))
	return on == surface.CLI || on == surface.Oneshot
}

// sendFlags validates the single-turn flags of a send to r and returns them. Only a finite send may be launched or unattended. An
// unattended turn approves every prompt, so only the message AgentService.Run sends is ever one (single.go), for a caller on this
// computer's own account and a session made for it (unattendedRun). The gate already made the sender the session's holder.
func (s *service) sendFlags(ctx context.Context, r *run, request *agentv1.SendRequest) (turnFlags, error) {
	single := singleOf(ctx)
	f := turnFlags{sent: true, finite: request.GetFinite(), launched: request.GetLaunched()}
	f.unattended = single != nil && single.unattended && f.finite
	switch {
	case f.launched && !f.finite:
		return f, connect.NewError(connect.CodeInvalidArgument, "Only a single-answer message can say an icebath turn started it. Mark it "+
			"finite or leave launched out.")
	case !f.unattended:
		return f, nil
	}
	return f, s.unattendedRun(ctx, r, single.made)
}

// unattendedRun returns nil when the caller in ctx may run the next reply of r without asking, and the refusal otherwise. Only a caller
// on this computer's own account may (this process, or a connection that redeemed a ticket from the private control channel for this
// account, never the server password a dashboard or another computer signs in with, nor a ticket minted for a signed-in person), and only
// for a session the run made itself or one made for single answers, never for a session a window, an editor or a chat app shows others.
func (s *service) unattendedRun(ctx context.Context, r *run, made bool) error {
	if !nativeOwner(ctx) {
		return foreignUnattended()
	}
	if made {
		return nil
	}
	r.mu.Lock()
	on := r.surface
	r.mu.Unlock()
	if singleSurface(on) {
		return nil
	}
	// A session nobody wrote to yet and nobody labelled is the run's own, whoever made it.
	store, err := s.agent.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return err
	}
	if strings.TrimSpace(session.GetSurface()) == "" && strings.TrimSpace(session.GetSource()) == "" && session.GetMessages() == 0 {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, "Only a session the run makes, or one made for single answers, can run a reply "+
		"without asking, and this one is shown in "+surfaceName(on)+". Run the message without unattended, or let the run make its own "+
		"session.")
}

// foreignUnattended refuses an unattended run to a caller that is not on the server's own computer.
func foreignUnattended() error {
	return connect.NewError(connect.CodePermissionDenied, "Only a client on the server's own computer can run a reply without asking. "+
		"Run the message without unattended.")
}

// nativeOwner reports whether the request comes from this computer's own account: this process, or a connection that redeemed an
// interactive ticket from the private control channel for itself rather than for a person a web front end signed in.
func nativeOwner(ctx context.Context) bool {
	if server.Own(ctx) {
		return true
	}
	grant, ticketed := server.Granted(ctx)
	return ticketed && grant.Purpose == server.PurposeInteractive && !strings.HasPrefix(grant.Subject, server.LoginSubjectPrefix)
}

// surfaceName names a session surface for a refusal, or says that none is known.
func surfaceName(on string) string {
	if on = strings.TrimSpace(on); on != "" {
		return on
	}
	return "an unknown client"
}

// finiteClarifyNotice tells the model of a single-answer turn that nobody is there to answer its question.
const finiteClarifyNotice = "Single-query mode: no user is available to answer. Pick the best choices using your own judgment, or " +
	"make the most reasonable assumption you can, and continue."

// finiteClarify is the answer to a question a single-answer turn asks: nobody would see it, so it is never shown and the model goes on.
func finiteClarify() tools.Reply {
	return tools.Reply{Answers: map[string][]string{}, Outcome: tools.Undelivered, Notice: finiteClarifyNotice}
}
