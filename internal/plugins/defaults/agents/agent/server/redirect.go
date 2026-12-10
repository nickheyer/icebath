package server

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The user's corrections that stopped the model request in flight, which the step that starts again reads. Each is a steer of the
// session's own agent, so it goes back into the queue in its place when no step reads it. A redirect whose corrections were all taken back
// still starts the stopped step again
type redirect struct {
	parts []*steer
}

// What the model reads with a correction that stopped its response: the heading of what came before the correction, the mark of the stop,
// the words before what showed of the response, the mark of a response that fell into a loop, and the line between two corrections
const (
	redirectContext = "[Context from the interrupted assistant response]"
	redirectMark    = "[This response was interrupted by a user correction.]"
	redirectVisible = "Visible response before the interruption:"
	redirectLooped  = "[the reply degenerated into a repetition loop and was interrupted]"
	redirectMore    = "[Additional user correction]"
)

// errRedirected ends a model call that a correction of the user stopped, or whose answer crossed one: the step is taken again with it
var errRedirected = errors.New("A correction from the user stopped the model request, so the step is taken again with it.")

// redirect corrects the reply running with the person's message, for a message that would stop the reply. While the reply's own model
// request is in flight it stops that request alone, its tools and subagents left running, and the step starts again with what showed of
// the stopped response kept and the correction after it (redirected); corrections that come before the step starts again join the first.
// While no such request is in flight, such as while tools run, and while a provider that runs a turn of its own answers, the message steers
// the reply instead, read at the next step or handed to that provider, and a long tool hands its work to the background. The person is told
// which. false, the message not taken, for a message with no text, while no reply runs, while a stop is pending, and for a subagent's
// session. The sender is the chat id of the person who sent it, empty for a window, a run or an agent
func (a *Agent) redirect(ctx context.Context, r *run, text string, voice bool, platform, sender string, by byline) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	r.mu.Lock()
	if !r.busy || r.child != nil || r.halt != "" {
		r.mu.Unlock()
		return false
	}
	// A provider that runs a turn of its own takes guidance as it goes, and stopping its request would stop that whole turn
	hosted := r.sent != nil && a.transports.Holds(r.sent.route)
	if r.request == nil || hosted {
		r.mu.Unlock()
		if !a.steerAll(ctx, r, text, voice, platform, sender, by) {
			return false
		}
		r.mu.Lock()
		a.notify(r, steeredNote(text))
		r.mu.Unlock()
		return true
	}
	if r.redirect == nil {
		r.redirect = &redirect{}
	}
	// The note of a spoken reply the person cut off goes with the next of their messages the agent reads
	r.redirect.parts = append(r.redirect.parts, &steer{seq: r.next(), text: text, display: by.written, from: fromPerson, voice: voice, cut: r.cut,
		admission: a.admit(r, text, by), platform: platform, byline: by})
	r.cut = false
	r.joined(sender)
	r.request()
	a.notify(r, agentlaunch.Redirected)
	count := len(r.redirect.parts)
	r.mu.Unlock()
	// The user is at the keyboard, so the window of automatic speed runs its length again
	a.present(r)
	log.Info().Str("session", r.sessionID()).Int("corrections", count).Msg("Stopped the model request to correct the reply")
	return true
}

// takeRedirect takes the corrections that wait for the step to start again, nil when none waits. While a stop is pending the stop wins and
// the corrections stay, for the reply's end to send them on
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

// redirecting reports whether a correction stopped the model request in flight, or crossed its answer, and waits for the step to start
// again. A pending stop wins over it
func (r *run) redirecting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.redirect != nil && r.halt == ""
}

// redirected applies the corrections that stopped the model request, as the stopped step starts again. What showed of the stopped response
// stays as an interrupted reply, its secrets masked; the hidden interrupted reply stands in its place when nothing showed, or when the text
// fell into a loop, which a model reads again and loops again, unless a reply is last already. The correction follows as the person's
// message in their own words, the model reading what came before it and the correction in its marks. What the hold kept back of the
// response was never shown and goes, and a late piece of the stopped attempt is fenced out. The inputs of the corrections pass to the
// claim of the running turn before their message is written, as those of steers do. A correction whose message could not be kept waits
// again, so the turn's end sends it on. A redirect whose corrections were all taken back drops what streamed, as the step asks again.
// Whether a correction was delivered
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
	// The corrections wait again before any that came since, in the order they came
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
		// The hidden reply keeps the correction from following another message of the user's side
		if role != sessionsv1.Role_ROLE_ASSISTANT {
			reply = contexts.Interrupt()
		}
	}
	shown := strings.Join(texts(d.parts), "\n\n")
	sent := redirectContext + "\n" + strings.Join(checkpoint, "\n\n") + "\n\n" + steerMarker(d.said())
	var attached []*sessionsv1.Attachment
	if refer != nil {
		// What the @ references of the person's words attach goes with them, as with a steer of theirs
		added, kept, err := refer(strings.Join(referable(d.parts), "\n\n"))
		if err != nil {
			a.tell(r, "⚠ "+err.Error())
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
	log.Info().Str("session", r.sessionID()).Int("partial", len(partial)).Msgf("Took the step again with %s",
		strs.Count(len(d.parts), "correction"))
	return true, nil
}

// The corrections as the model reads them, each after the one before it
func (d *redirect) said() string {
	said := make([]string, len(d.parts))
	for i, s := range d.parts {
		said[i] = s.words()
	}
	return strings.Join(said, "\n\n"+redirectMore+"\n")
}

// retractRedirect takes back the corrections a chat app knows by the message id that no step read yet, their records in the store
// settled, as the person took the message back there. The stopped step starts again all the same. r.mu held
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

// Whether a person stopped the reply for the cause: a stop they asked for, a message that stopped it, a new session or a cancel with no
// cause of its own. Every other cause is icebath's
func personStop(halt string) bool {
	switch halt {
	case hooks.StopAsked, hooks.StopInterrupted, hooks.StopNewSession, hooks.StopCancelled:
		return true
	}
	return false
}

// The part of icebath that stopped the reply for the cause, as one word, empty for a person's stop and for none
func issuer(halt string) string {
	if halt = strings.TrimSpace(halt); halt == "" || personStop(halt) {
		return ""
	}
	return strings.ReplaceAll(halt, " ", "_")
}

// interruptedReason is the exit of a turn a stop cut short during its model request: interrupted_during_api_call, with the part of icebath
// that stopped it when no person did
func interruptedReason(halt string) string {
	if who := issuer(halt); who != "" {
		return agentfailure.ExitInterrupted + "(" + who + ")"
	}
	return agentfailure.ExitInterrupted
}

// haltReason is the exit of a turn a stop ended outside its model request: interrupted_by_user for a person's stop, interrupted_by_system
// with the part of icebath that stopped it otherwise
func haltReason(halt string) string {
	if who := issuer(halt); who != "" {
		return "interrupted_by_system(" + who + ")"
	}
	return "interrupted_by_user"
}
