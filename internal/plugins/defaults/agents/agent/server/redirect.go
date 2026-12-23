package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// redirect holds user corrections that interrupted an in-flight model request until the step restarts.
type redirect struct {
	parts []*steer
}

// Markers framing interrupted response context and user corrections for model replay.
const (
	redirectContext = "[Context from the interrupted assistant response]"
	redirectMark    = "[This response was interrupted by a user correction.]"
	redirectVisible = "Visible response before the interruption:"
	redirectLooped  = "[the reply degenerated into a repetition loop and was interrupted]"
	redirectMore    = "[Additional user correction]"
)

// errRedirected aborts an in-flight model call when a user correction interrupts it.
var errRedirected = errors.New("A user correction interrupted the model request, so the step is retried.")

// Outcomes of a correction sent to a running reply, as reported by RedirectResponse.status.
const (
	correctionRedirected = "redirected"
	correctionSteered    = "steered"
	correctionQueued     = "queued"
	correctionRejected   = "rejected"
)

// redirect interrupts an in-flight model call with a user correction, or falls back to steering when idle or provider-hosted.
func (a *Agent) redirect(ctx context.Context, r *run, text string, voice bool, platform, sender string, by byline) bool {
	return a.corrected(ctx, r, text, voice, platform, sender, by) != ""
}

// corrected hands a user correction to the running reply and returns how it was taken: correctionRedirected when the in-flight model
// call restarts with it, correctionSteered when the reply reads it at its next step, or "" when the reply cannot take it.
func (a *Agent) corrected(ctx context.Context, r *run, text string, voice bool, platform, sender string, by byline) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	r.mu.Lock()
	if !r.busy || r.child != nil || r.halt != "" {
		r.mu.Unlock()
		return ""
	}
	// Provider-hosted turns accept mid-turn steering directly without cancelling the active request.
	hosted := r.sent != nil && a.transports.Holds(r.sent.route)
	if r.request == nil || hosted {
		r.mu.Unlock()
		if !a.steerAll(ctx, r, text, voice, platform, sender, by) {
			return ""
		}
		r.mu.Lock()
		a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_STEERED, text)
		r.mu.Unlock()
		return correctionSteered
	}
	if r.redirect == nil {
		r.redirect = &redirect{}
	}
	// Carry any speech-interruption flag onto the next user message.
	r.redirect.parts = append(r.redirect.parts, &steer{seq: r.next(), text: text, display: by.written, from: fromPerson, voice: voice, cut: r.cut,
		heard: r.heard, admission: a.admit(r, text, by), platform: platform, byline: by})
	r.cut, r.heard = false, ""
	r.joined(sender)
	r.request()
	a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_REDIRECTED, "")
	count := len(r.redirect.parts)
	r.mu.Unlock()
	// Refresh the automatic-speed idle timer on user input.
	a.present(r)
	log.Info().Str("session", r.sessionID()).Int("corrections", count).Msg("Interrupted model request for user redirect")
	return correctionRedirected
}

// Redirect corrects the running reply of a session in one call. The in-flight model call restarts with the correction when it can.
// While the context is being summarized, or when the reply cannot take a correction, the text is queued for the next reply so it is
// not lost. With no reply running the correction is rejected, and the client sends it as an ordinary message.
func (a *Agent) Redirect(ctx context.Context, id, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, "The correction is empty. Type what the reply should do instead.")
	}
	r := a.serving(ctx, id)
	if r == nil {
		if err := a.elsewhere(id); err != nil {
			return "", err
		}
		return correctionRejected, nil
	}
	return a.redirectRun(ctx, r, text)
}

// redirectRun applies a trimmed user correction to the running reply on r, queuing it when summarizing or when r cannot take it directly.
func (a *Agent) redirectRun(ctx context.Context, r *run, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, "The correction is empty. Type what the reply should do instead.")
	}
	r.mu.Lock()
	busy, summarizing := r.busy, r.cx.running
	r.mu.Unlock()
	if !busy {
		return correctionRejected, nil
	}
	by := byline{author: tools.AuthorOf(ctx)}
	// A correction that reaches the provider while the context is being summarized would abort the summary, so it waits its turn.
	if !summarizing {
		if how := a.corrected(ctx, r, text, false, "", "", by); how != "" {
			return how, nil
		}
	}
	if err := a.wrote(ctx, r.sessionID(), writing{text: text, waits: true, byline: by}); err != nil {
		return "", err
	}
	return correctionQueued, nil
}

// Redirect hands a correction to the running reply, once per request ID.
func (s *service) Redirect(ctx context.Context, request *agentv1.RedirectRequest) (*agentv1.RedirectResponse, error) {
	request.Text = pasted.Sanitize(request.GetText())
	text := strings.TrimSpace(request.GetText())
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The correction is empty. Type what the reply should do instead.")
	}
	return once(ctx, s.agent, &s.keyed.redirect, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.RedirectResponse, error) {
			session, crossed, err := s.agent.currentSession(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			if crossed {
				return nil, continuedElsewhere()
			}
			id := session.GetId()
			r := s.agent.serving(ctx, id)
			if r == nil {
				if err := s.agent.elsewhere(id); err != nil {
					return nil, err
				}
				return &agentv1.RedirectResponse{Status: correctionRejected, Text: text}, nil
			}
			if r.profileName() != session.GetProfile() {
				return nil, continuedElsewhere()
			}
			r, err = s.agent.gate(ctx, request.GetProfile(), r.sessionID())
			if err != nil {
				return nil, err
			}
			status, err := s.agent.redirectRun(ctx, r, text)
			if err != nil {
				return nil, err
			}
			s.agent.touch(server.WindowID(ctx), r.sessionID())
			return &agentv1.RedirectResponse{Status: status, Text: text}, nil
		})
}

// takeRedirect drains pending redirect corrections unless a stop is pending.
func (r *run) takeRedirect() *redirect {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.halt != "" {
		return nil
	}
	d := r.redirect
	r.redirect = nil
	return d
}

// redirecting reports whether redirect corrections are waiting and no stop is pending.
func (r *run) redirecting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.redirect != nil && r.halt == ""
}

// redirected persists any partial non-looping response and the interrupting user corrections, then triggers step retry.
func (a *Agent) redirected(store sessions.Store, r *run) (bool, error) {
	d := r.takeRedirect()
	if d == nil {
		return false, nil
	}
	r.writer.Add(1)
	r.hold.reset()
	if len(d.parts) == 0 {
		r.restart()
		return false, nil
	}
	// Re-queue corrections ahead of any newly arrived items if persistence fails.
	back := func() {
		r.mu.Lock()
		if r.redirect != nil {
			d.parts = append(d.parts, r.redirect.parts...)
		}
		r.redirect = d
		r.mu.Unlock()
	}
	settings := a.settings(r)
	r.mu.Lock()
	partial := strings.TrimFunc(transport.StripReasoning(r.text.String()), strs.Space)
	refer := r.referring
	r.mu.Unlock()
	checkpoint := []string{redirectMark}
	var reply *sessionsv1.Message
	switch {
	case partial != "" && transport.Runaway(partial):
		checkpoint = append(checkpoint, redirectLooped)
	case partial != "":
		shown := terminal.RedactReply(settings, partial)
		checkpoint = append(checkpoint, redirectVisible, shown)
		reply = &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: shown, FinishReason: sessions.StatusInterrupted}
	}
	if reply == nil {
		role, err := store.LastRole(a.ctx, r.sessionID())
		if err != nil {
			back()
			return false, err
		}
		// Insert a hidden interruption marker so the correction does not follow another user message.
		if role != sessionsv1.Role_ROLE_ASSISTANT {
			reply = contexts.Interrupt()
		}
	}
	shown := strings.Join(texts(d.parts), "\n\n")
	sent := redirectContext + "\n" + strings.Join(checkpoint, "\n\n") + "\n\n" + steerMarker(d.said())
	var attached []*sessionsv1.Attachment
	if refer != nil {
		// Resolve @-references attached to the redirect corrections.
		added, kept, err := refer(strings.Join(referable(d.parts), "\n\n"))
		if err != nil {
			a.warn(r, err.Error())
		} else if added != "" {
			sent += "\n\n" + added
		}
		attached = kept
	}
	if reply != nil {
		if err := a.append(store, r, reply); err != nil {
			back()
			return false, err
		}
	}
	var inputs []string
	for _, s := range d.parts {
		if s.admission != "" {
			inputs = append(inputs, s.admission)
		}
	}
	claim, passed := a.passSteers(store, r, inputs)
	correction := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: shown, Sent: sent, Display: "steer", PlatformId: platforms(d.parts),
		Attachments: attached}
	if err := a.append(store, r, correction); err != nil {
		if claim != nil {
			a.revertSteers(store, r, claim, passed)
		}
		back()
		return false, err
	}
	if claim != nil {
		deliveredSteers(claim, passed)
	}
	for _, s := range d.parts {
		if passed[s.admission] != "" {
			r.ledger.forget(s.admission)
			continue
		}
		a.settleAdmission(r, s.admission)
	}
	log.Info().Str("session", r.sessionID()).Int("partial", len(partial)).Msgf("Retrying step with %s",
		strs.Count(len(d.parts), "correction"))
	return true, nil
}

// said formats all redirect corrections sequentially for the model.
func (d *redirect) said() string {
	said := make([]string, len(d.parts))
	for i, s := range d.parts {
		said[i] = s.words()
	}
	return strings.Join(said, "\n\n"+redirectMore+"\n")
}

// retractRedirect removes unconsumed redirect corrections matching platform ID and settles their ledger rows (r.mu held).
func (a *Agent) retractRedirect(r *run, platform string) {
	if r.redirect == nil || platform == "" {
		return
	}
	r.redirect.parts = slices.DeleteFunc(r.redirect.parts, func(s *steer) bool {
		if s.platform != platform {
			return false
		}
		s.dropped = true
		a.settleAdmission(r, s.admission)
		return true
	})
}

// personStop reports whether halt was initiated by a user action rather than an internal system stop.
func personStop(halt string) bool {
	switch halt {
	case hooks.StopAsked, hooks.StopInterrupted, hooks.StopNewSession, hooks.StopCancelled:
		return true
	}
	return false
}

// issuer normalizes internal stop reasons into a single identifier, or empty for user stops.
func issuer(halt string) string {
	if halt = strings.TrimSpace(halt); halt == "" || personStop(halt) {
		return ""
	}
	return strings.ReplaceAll(halt, " ", "_")
}

// interruptedReason returns the turn exit reason for an interruption during an API call.
func interruptedReason(halt string) string {
	if who := issuer(halt); who != "" {
		return agentfailure.ExitInterrupted + "(" + who + ")"
	}
	return agentfailure.ExitInterrupted
}

// haltReason returns the turn exit reason for an interruption outside an API call.
func haltReason(halt string) string {
	if who := issuer(halt); who != "" {
		return "interrupted_by_system(" + who + ")"
	}
	return "interrupted_by_user"
}
