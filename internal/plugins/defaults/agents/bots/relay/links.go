package relay

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Timings for messages a relaying client carries to bots on its other connections
const (
	// Only a roster synced this recently proves a relayed bot is offline; an older one says nothing.
	linkFresh = 10 * time.Minute
	// Longest a relayed message waits for its reply: a client's own delivery budget for the first carry and for one replay, plus margins.
	linkWait = 52 * time.Minute
	// Longest a relayed message waits for a client to pick it up when its sender's profile sets no message lifetime.
	linkStale = 6 * time.Hour
)

// Offline reports a relayed bot its client lists as offline, so nothing was queued.
type Offline struct {
	Bot, Where string
}

func (o *Offline) Error() string {
	return fmt.Sprintf("@%s on %s is offline right now, so the message was NOT queued. Try again once that machine reconnects to the "+
		"relaying client.", o.Bot, o.Where)
}

// Carried is a relayed delivery handed to a client by Drain.
type Carried struct {
	mail.Delivery
	// Remote profile of the target bot, from the relayed roster, or empty when the roster no longer lists it
	Profile string
	// Whether an earlier drain already claimed the delivery and its reply has not arrived
	Replayed bool
}

// reachable refuses a relayed message whose target a freshly synced roster lists as offline or no longer lists. Unknown liveness lets the
// message queue.
func (r *Relay) reachable(ctx context.Context, m mail.Mail) error {
	links, at, err := r.store.Links(ctx)
	if err != nil || at.IsZero() || time.Since(at) > linkFresh {
		return nil
	}
	for _, link := range links {
		if strings.EqualFold(link.Connection, m.Link) && strings.EqualFold(link.Handle, m.Bot) {
			if link.Online != nil && !*link.Online {
				return &Offline{Bot: m.Bot, Where: strs.Filled(link.Label, link.Connection)}
			}
			return nil
		}
	}
	return &Offline{Bot: m.Bot, Where: m.Link}
}

// Drain claims every relayed delivery waiting for a client and returns them with the claimed deliveries that still have no reply, oldest
// first: those the bot of profile sent, or every one when profile is empty. A replayed delivery keeps its ID, so the receiving icebath
// admits it once however often it is carried, and it carries the stop reason once its sender asked to stop it.
func (r *Relay) Drain(ctx context.Context, profile string) ([]Carried, error) {
	now := time.Now()
	r.lapseLinks(ctx, now)
	out, err := r.store.Outgoing(ctx, profile)
	if err != nil {
		return nil, err
	}
	var queued []string
	for _, d := range out {
		if d.Status == mail.Queued {
			queued = append(queued, d.ID)
		}
	}
	claimed, err := r.store.Hand(ctx, queued)
	if err != nil {
		return nil, err
	}
	mine := make(map[string]bool, len(claimed))
	for _, id := range claimed {
		mine[id] = true
	}
	links, _, err := r.store.Links(ctx)
	if err != nil {
		return nil, err
	}
	carried := make([]Carried, len(out))
	for i, d := range out {
		carried[i] = Carried{Delivery: d, Replayed: !mine[d.ID]}
		if mine[d.ID] {
			carried[i].Status, carried[i].Tries = mail.Running, d.Tries+1
			if carried[i].Started.IsZero() {
				carried[i].Started = now
			}
		}
		for _, link := range links {
			if strings.EqualFold(link.Connection, d.Link) && strings.EqualFold(link.Handle, d.Bot) {
				carried[i].Profile = link.Profile
				break
			}
		}
	}
	if len(out) > 0 {
		log.Info().Int("claimed", len(claimed)).Int("replayed", len(out)-len(claimed)).Msg("Relaying client drained bot messages")
	}
	return carried, nil
}

// Reply ends a relayed delivery with the reply or error its client reported. The first outcome stands, so a later report for an ended
// delivery returns it unchanged.
func (r *Relay) Reply(ctx context.Context, d mail.Delivery, reply, problem, reason string) (mail.Delivery, error) {
	if mail.Ended(d.Status) {
		return d, nil
	}
	return r.settleRelayed(ctx, d, relayedEnd(d, reply, problem, reason))
}

// Reasons a client may report for a relayed message that never reached its bot, so resending is safe: the receiving icebath's refusals
// and the client's own when it could not hand the message over at all.
var undelivered = map[string]bool{mail.NotSent: true, mail.Busy: true, mail.Expired: true, mail.NoBot: true, mail.Looping: true,
	mail.Unreached: true, mail.Offline: true, mail.Rejected: true, "unknown_profile": true, "invalid_params": true,
	"runtime_unavailable": true}

// Reasons a client may report when the relayed message may have run but its outcome is unknown.
var unsure = map[string]bool{mail.Unsure: true, mail.Lapsed: true, mail.CutOff: true}

// relayedEnd maps a client's report for a relayed delivery to its outcome.
func relayedEnd(d mail.Delivery, reply, problem, reason string) mail.End {
	reason, problem = strings.TrimSpace(reason), strings.TrimSpace(problem)
	if problem == "" && reason == "" {
		return settled(reply)
	}
	why := strs.Full(strs.Filled(problem, fmt.Sprintf("The relaying client reported %s for the message to @%s without details.",
		strs.Filled(reason, mail.Unknown), d.To())))
	switch {
	case undelivered[reason]:
		return mail.End{Status: mail.Refused, Reason: reason, Error: why}
	case reason == mail.Stopped || reason == "cancelled":
		return mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: why}
	case unsure[reason]:
		return mail.End{Status: mail.Ambiguous, Reason: reason, Error: why}
	}
	return mail.End{Status: mail.Failed, Reason: strs.Filled(reason, mail.Unknown), Error: why}
}

// lapseLinks ends relayed deliveries no client picked up within their lifetime, and claimed ones whose reply never arrived.
func (r *Relay) lapseLinks(ctx context.Context, now time.Time) {
	out, err := r.store.Outgoing(ctx, "")
	if err != nil {
		log.Warn().Err(err).Msg("Could not read relayed bot messages")
		return
	}
	for _, d := range out {
		switch d.Status {
		case mail.Queued:
			age := now.Sub(d.Created)
			life := r.lifetime(d.Author.Profile)
			if life <= 0 {
				life = linkStale
			}
			if age <= life {
				continue
			}
			r.settleRelayed(ctx, d, refusal(mail.Expired, fmt.Sprintf("The message to @%s waited %s for a relaying client to pick it up, so "+
				"it was not delivered. It is safe to send it again once the client reconnects.", d.To(), waited(age, life))))
		default:
			started := d.Started
			if started.IsZero() {
				started = d.Updated
			}
			if started.IsZero() {
				started = d.Created
			}
			if now.Sub(started) > linkWait {
				r.settleRelayed(ctx, d, mail.End{Status: mail.Ambiguous, Reason: mail.Lapsed, Error: fmt.Sprintf("A relaying client picked up "+
					"the message to @%s but never reported how it ended within %s. It will not be retried, so resend it only if it matters.",
					d.To(), strs.Span(linkWait))})
			}
		}
	}
}

// settleRelayed records the outcome of a relayed delivery, queues the answer for a sending bot, and tells a sending user.
func (r *Relay) settleRelayed(ctx context.Context, d mail.Delivery, end mail.End) (mail.Delivery, error) {
	f := newFollow(r, d)
	end.Answer = f.answerOf(end)
	done, changed, err := r.store.Settle(context.WithoutCancel(ctx), d.ID, end)
	if err != nil {
		log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record relayed bot message outcome")
		return d, err
	}
	if changed {
		log.Info().Str("delivery", d.ID).Str("to", d.To()).Str("status", done.Status).Str("reason", done.Reason).
			Msg("Finished relayed bot message")
		f.tell(done)
	}
	return done, nil
}

// lapseFans answers fan-out groups that outlived their bound, describing each member still pending by its target's live state.
func (r *Relay) lapseFans(ctx context.Context) {
	fans, err := r.store.Overdue(ctx, mail.FanWait)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read overdue bot fan-out groups")
		return
	}
	for _, fan := range fans {
		found, err := r.store.Members(ctx, fan)
		if err != nil {
			log.Warn().Str("fan", fan).Err(err).Msg("Could not read bot fan-out group")
			continue
		}
		states := map[string]string{}
		for _, d := range found {
			if !mail.Ended(d.Status) {
				states[d.ID] = r.StateOf(ctx, d)
			}
		}
		if err := r.store.Join(ctx, fan, states); err != nil {
			log.Warn().Str("fan", fan).Err(err).Msg("Could not answer overdue bot fan-out group")
			continue
		}
		log.Info().Str("fan", fan).Int("pending", len(states)).Msg("Answered bot fan-out group after its wait")
	}
}

// Answering returns the delivery whose reply is running in the named profile's Bot Session, and false when none is.
func (r *Relay) Answering(ctx context.Context, name string) (mail.Delivery, bool, error) {
	return r.store.Answering(ctx, name)
}

// StateOf returns the live state of an unsettled delivery's target: its local Bot Session's state, the state its peer last reported
// (or unreachable), or empty for ended and relayed deliveries.
func (r *Relay) StateOf(ctx context.Context, d mail.Delivery) string {
	switch {
	case mail.Ended(d.Status):
		return ""
	case d.Peer != "":
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.remote[d.ID]
	case d.Target == "":
		return ""
	}
	return r.State(ctx, d.Target)
}

// heard records the live state a peer reported for a delivery this process polls, clearing it when state is empty.
func (r *Relay) heard(id, state string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state == "" {
		delete(r.remote, id)
		return
	}
	r.remote[id] = state
}

// unsilenced strips a trailing silence marker from a reply that also says something, so the sender never reads the marker as prose.
func unsilenced(text string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(text), "*`_ ")
	n := len(runner.Silent)
	if len(trimmed) <= n || !strings.EqualFold(trimmed[len(trimmed)-n:], runner.Silent) {
		return text
	}
	return strings.TrimRight(strings.TrimSpace(trimmed[:len(trimmed)-n]), "*`_ ")
}
