package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timings for delivering a message to a peer icebath instance
const (
	// Long-poll wait duration (seconds) for peer receipt polling and safety margin. Combined duration fits within one claim lease.
	receiptWait   = 15
	receiptMargin = 10 * time.Second
	// Maximum duration a peer can remain unreachable during receipt polling before the delivery outcome is marked unknown
	unreachedFor = 30 * time.Minute
	// Backoff delay between failed receipt poll attempts
	retryReading = 5 * time.Second
)

// Error codes returned by the bot HTTP API for refused requests
const (
	CodeNoBot    = "no_bot"
	CodeTaken    = "taken"
	CodeInvalid  = "invalid"
	CodeNotFound = "not_found"
	CodeRefused  = "refused"
	CodeClosed   = "closed"
	CodeBusy     = "busy"
	// The caller may act only for its own profile.
	CodeDenied = "denied"
)

// Sends a delivery to the target peer bot, polls its receipt until completion while renewing the lease and forwarding cancellations,
// and records the peer's final outcome locally.
func (f *follow) carry(ctx context.Context) {
	r := f.relay
	d := f.delivery
	cfg := r.config.In(d.Author.Profile)
	target, err := r.peers.Target(cfg, d.Peer)
	if err != nil {
		f.end(ctx, refusal(mail.Unreached, strs.Full(err.Error())+" The message was not delivered. It is safe to send it again."))
		return
	}
	if d.Run == "" {
		receipt, sent, err := f.hand(ctx, target)
		if err != nil {
			if !sent {
				f.end(ctx, f.unhanded(err))
				return
			}
			// Request may have reached the peer, so poll its receipt using the same delivery ID
			log.Info().Str("delivery", d.ID).Str("peer", target.String()).Err(err).Msg("Message to peer bot may have been delivered")
		} else if mail.Ended(receipt.Status) {
			f.settleAs(ctx, receipt)
			return
		}
		launched, err := r.store.Launch(context.WithoutCancel(ctx), d.ID, r.process(), receipt.Session, strs.Filled(receipt.Run, "peer"))
		if err != nil {
			log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not record peer bot message delivery")
			return
		}
		f.delivery = launched
		if receipt.Status == mail.Running {
			f.begin(ctx)
		}
	}
	f.attend(ctx, target)
}

// Submits the delivery to the peer and returns the receipt and whether the request may have reached the peer on error.
func (f *follow) hand(ctx context.Context, target peers.Target) (mail.Receipt, bool, error) {
	r := f.relay
	d := f.delivery
	icebath, err := r.store.Icebath(ctx)
	if err != nil {
		return mail.Receipt{}, false, err
	}
	var receipt mail.Receipt
	err = target.Call(ctx, peers.Call{Method: http.MethodPost, Path: roster.Route(d.Bot, "messages"), Body: f.letter(icebath)}, &receipt)
	if failure, ok := errors.AsType[*peers.Failure](err); ok {
		return mail.Receipt{}, failure.Sent && (failure.Status == 0 || failure.Status >= 500), err
	}
	return receipt, false, err
}

// Builds the mail.Letter payload sent to a peer's bot endpoint.
func (f *follow) letter(icebath string) mail.Letter {
	d := f.delivery
	return mail.Letter{ID: d.ID, Text: d.Message, From: mail.Sender{Handle: d.Author.Handle, Name: d.Author.Name, Icebath: icebath,
		Person: d.Author.Kind == mail.FromPerson, Hops: d.Author.Hops}}
}

// Maps a pre-acceptance peer call failure to a refusal outcome.
func (f *follow) unhanded(err error) mail.End {
	failure, ok := errors.AsType[*peers.Failure](err)
	switch {
	case ok && failure.Code == CodeNoBot:
		return refusal(mail.NoBot, strs.Full(failure.Error())+" The peer does not have that bot, so the message was not delivered.")
	case ok && failure.Status == http.StatusNotFound:
		return refusal(mail.Rejected, strs.Full(failure.Error())+" The peer does not accept bot messages, so the message was not delivered.")
	case ok && failure.Status != 0:
		return refusal(mail.Rejected, strs.Full(failure.Error())+" The message was not delivered. It is safe to send it again.")
	}
	return refusal(mail.Unreached, strs.Full(err.Error())+" The message was not delivered. It is safe to send it again.")
}

// Polls the delivery receipt on the peer until completion, renewing the local lease and forwarding stop requests.
// Gives up as Ambiguous after unreachedFor of unreachable errors, or marks the delivery NotSent if the peer has no matching record.
func (f *follow) attend(ctx context.Context, target peers.Target) {
	r := f.relay
	d := f.delivery
	defer r.heard(d.ID, "")
	var failing time.Time
	stopped := false
	for {
		select {
		case <-ctx.Done():
			f.free(ctx)
			return
		case <-f.leaving:
			f.free(ctx)
			return
		default:
		}
		found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process())
		switch {
		case err != nil:
			log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not renew claim on peer bot message")
		case !held:
			return
		case found.Stop != "" && !stopped:
			f.mu.Lock()
			f.why, f.asked = found.Stop, true
			f.mu.Unlock()
			stopped = f.ask(ctx, target, found.Stop)
		}
		var receipt mail.Receipt
		err = target.Call(ctx, peers.Call{Path: roster.Route("", "messages", d.ID) + "?wait=" + strconv.Itoa(receiptWait),
			Timeout: receiptWait*time.Second + receiptMargin}, &receipt)
		failure, refused := errors.AsType[*peers.Failure](err)
		switch {
		case err == nil && mail.Ended(receipt.Status):
			f.settleAs(ctx, receipt)
			return
		case err == nil:
			failing = time.Time{}
			r.heard(d.ID, strs.Filled(receipt.State, map[bool]string{true: Working}[receipt.Status == mail.Running]))
			if receipt.Status == mail.Running {
				f.begin(ctx)
			}
			continue
		case refused && failure.Code == CodeNotFound:
			f.unsent(ctx, target)
			return
		case refused && !failure.Retryable():
			f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Rejected, Error: strs.Full(failure.Error()) + " The peer accepted the message, so " +
				"whether it was answered is unknown. Do not send it again."})
			return
		}
		if failing.IsZero() {
			failing = time.Now()
		}
		r.heard(d.ID, "unreachable")
		if time.Since(failing) >= unreachedFor {
			f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Unreached, Error: fmt.Sprintf("%s The peer accepted the message and has been "+
				"unreachable for %s, so whether it was answered is unknown. Do not send it again.", strs.Full(err.Error()),
				strs.Span(unreachedFor))})
			return
		}
		timer := time.NewTimer(retryReading)
		select {
		case <-ctx.Done():
		case <-f.leaving:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// Marks the delivery as running once the peer begins generating a reply.
func (f *follow) begin(ctx context.Context) {
	f.mu.Lock()
	began := f.began
	f.began = true
	f.mu.Unlock()
	if began {
		return
	}
	if _, err := f.relay.store.Begin(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process()); err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Err(err).Msg("Could not record reply start for bot message")
	}
}

// Sends a stop request to the peer for this delivery and returns whether the peer accepted it.
func (f *follow) ask(ctx context.Context, target peers.Target, why string) bool {
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: roster.Route("", "messages", f.delivery.ID, "stop"),
		Body: map[string]any{"why": why}}, nil)
	if err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Str("peer", target.String()).Err(err).Msg("Could not forward stop request to peer")
		return false
	}
	return true
}

// Records the delivery outcome using the final peer receipt.
func (f *follow) settleAs(ctx context.Context, receipt mail.Receipt) {
	f.end(ctx, mail.End{Status: receipt.Status, Reason: receipt.Reason, Error: receipt.Error, Reply: receipt.Reply, Silent: receipt.Silent})
}

// Resolves a delivery missing on the peer by marking it unsent on the peer first, then refusing it locally.
func (f *follow) unsent(ctx context.Context, target peers.Target) {
	d := f.delivery
	icebath, err := f.relay.store.Icebath(ctx)
	if err == nil {
		var receipt mail.Receipt
		err = target.Call(ctx, peers.Call{Method: http.MethodPost, Path: roster.Route(d.Bot, "messages", d.ID, "settle"),
			Body: f.letter(icebath)}, &receipt)
		if err == nil && receipt.Status != mail.Refused {
			// The peer actually had the message
			f.settleOr(ctx, target, receipt)
			return
		}
	}
	if err != nil {
		f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Unreached, Error: strs.Full(err.Error()) + " The peer may have accepted the " +
			"message, so whether it was answered is unknown. Do not send it again."})
		return
	}
	f.end(ctx, refusal(mail.NotSent, "Peer "+target.String()+" never received the message, so it was not delivered. It is safe to send it "+
		"again."))
}

// Completes the delivery if the receipt is terminal, or resumes receipt polling.
func (f *follow) settleOr(ctx context.Context, target peers.Target, receipt mail.Receipt) {
	if mail.Ended(receipt.Status) {
		f.settleAs(ctx, receipt)
		return
	}
	f.attend(ctx, target)
}
