package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Timings of a delivery carried to the icebath of a peer
const (
	// Seconds the peer is asked to hold the answer of a read of a receipt until the delivery ends, and more than that the exchange may
	// take: together within the time a claim holds, as the claim is renewed before each read
	receiptWait   = 15
	receiptMargin = 10 * time.Second
	// Longest the peer may not answer as its receipt is read before what came of the delivery is given up as not known
	unreachedFor = 30 * time.Minute
	// Between two reads of a receipt that failed
	retryReading = 5 * time.Second
)

// Words of the refusals of the routes of the bots, as the icebath that refused names them
const (
	CodeNoBot    = "no_bot"
	CodeTaken    = "taken"
	CodeInvalid  = "invalid"
	CodeNotFound = "not_found"
	CodeRefused  = "refused"
	CodeClosed   = "closed"
	CodeBusy     = "busy"
)

// Carries the delivery to the bot of the peer it goes to: handed over under its id unless it was before, which the same id again makes
// harmless, then its receipt read and held open by the peer until it ended, the claim renewed meanwhile and a stop asked of it passed on;
// settled as the peer settled it, the answer going back to the bot that sent it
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
			// It may have reached the peer, which is asked for its receipt under the same id
			log.Info().Str("delivery", d.ID).Str("peer", target.String()).Err(err).Msg("A message to a peer bot may have been delivered")
		} else if mail.Ended(receipt.Status) {
			f.settleAs(ctx, receipt)
			return
		}
		launched, err := r.store.Launch(context.WithoutCancel(ctx), d.ID, r.process, receipt.Session, strs.Filled(receipt.Run, "peer"))
		if err != nil {
			log.Warn().Str("delivery", d.ID).Err(err).Msg("A peer bot message's delivery could not be recorded")
			return
		}
		f.delivery = launched
		if receipt.Status == mail.Running {
			f.begin(ctx)
		}
	}
	f.attend(ctx, target)
}

// Hands the delivery to the peer: its receipt, and whether the request may have reached the peer when it failed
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

// The delivery as the routes of the bots of the peer take it, from this icebath of the id given: the message as its sender wrote it, from
// a bot of this icebath or a person on one of its profiles, with the message of the exchange the chain of the bot counted it as
func (f *follow) letter(icebath string) mail.Letter {
	d := f.delivery
	return mail.Letter{ID: d.ID, Text: d.Message, From: mail.Sender{Handle: d.Author.Handle, Name: d.Author.Name, Icebath: icebath,
		Person: d.Author.Kind == mail.FromPerson, Hops: d.Author.Hops}}
}

// The end of a delivery the peer did not take: refused by its bots for what they named, or not reached
func (f *follow) unhanded(err error) mail.End {
	failure, ok := errors.AsType[*peers.Failure](err)
	switch {
	case ok && failure.Code == CodeNoBot:
		return refusal(mail.NoBot, strs.Full(failure.Error())+" It has no such bot, so the message was not delivered.")
	case ok && failure.Status == http.StatusNotFound:
		return refusal(mail.Rejected, strs.Full(failure.Error())+" It does not accept messages from bots, so the message was not delivered.")
	case ok && failure.Status != 0:
		return refusal(mail.Rejected, strs.Full(failure.Error())+" The message was not delivered. It is safe to send it again.")
	}
	return refusal(mail.Unreached, strs.Full(err.Error())+" The message was not delivered. It is safe to send it again.")
}

// Reads the receipt of the delivery at the peer until it ended, each read held open by the peer until it changes, the claim renewed
// between reads and a stop asked of it passed on to the peer. A peer that does not answer is asked again until it did not for half an
// hour, after which what came of the delivery is not known. One that lost the delivery has it settled as never sent there and here
func (f *follow) attend(ctx context.Context, target peers.Target) {
	r := f.relay
	d := f.delivery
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
		found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process)
		switch {
		case err != nil:
			log.Warn().Str("delivery", d.ID).Err(err).Msg("The claim on a message to a peer bot could not be renewed")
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
			if receipt.Status == mail.Running {
				f.begin(ctx)
			}
			continue
		case refused && failure.Code == CodeNotFound:
			f.unsent(ctx, target)
			return
		case refused && !failure.Retryable():
			f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Rejected, Error: strs.Full(failure.Error()) + " It took the message, so " +
				"whether it was answered is not known. Don't send it again."})
			return
		}
		if failing.IsZero() {
			failing = time.Now()
		}
		if time.Since(failing) >= unreachedFor {
			f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Unreached, Error: fmt.Sprintf("%s It took the message and could not be "+
				"reached for %s since, so whether it was answered is not known. Don't send it again.", strs.Full(err.Error()),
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

// Notes that the reply to the delivery began, once
func (f *follow) begin(ctx context.Context) {
	f.mu.Lock()
	began := f.began
	f.began = true
	f.mu.Unlock()
	if began {
		return
	}
	if _, err := f.relay.store.Begin(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process); err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Err(err).Msg("The start of a reply to a bot message could not be recorded")
	}
}

// Asks the peer to stop the delivery. Whether it took the ask
func (f *follow) ask(ctx context.Context, target peers.Target, why string) bool {
	err := target.Call(ctx, peers.Call{Method: http.MethodPost, Path: roster.Route("", "messages", f.delivery.ID, "stop"),
		Body: map[string]any{"why": why}}, nil)
	if err != nil {
		log.Warn().Str("delivery", f.delivery.ID).Str("peer", target.String()).Err(err).Msg("A stop could not be passed on to a peer")
		return false
	}
	return true
}

// Settles the delivery as the peer settled it
func (f *follow) settleAs(ctx context.Context, receipt mail.Receipt) {
	f.end(ctx, mail.End{Status: receipt.Status, Reason: receipt.Reason, Error: receipt.Error, Reply: receipt.Reply, Silent: receipt.Silent})
}

// Settles a delivery the peer has no record of as never sent, there first so it never takes it later, then here
func (f *follow) unsent(ctx context.Context, target peers.Target) {
	d := f.delivery
	icebath, err := f.relay.store.Icebath(ctx)
	if err == nil {
		var receipt mail.Receipt
		err = target.Call(ctx, peers.Call{Method: http.MethodPost, Path: roster.Route(d.Bot, "messages", d.ID, "settle"),
			Body: f.letter(icebath)}, &receipt)
		if err == nil && receipt.Status != mail.Refused {
			// It took the message after all
			f.settleOr(ctx, target, receipt)
			return
		}
	}
	if err != nil {
		f.end(ctx, mail.End{Status: mail.Ambiguous, Reason: mail.Unreached, Error: strs.Full(err.Error()) + " The peer may have taken the " +
			"message, so whether it was answered is not known. Don't send it again."})
		return
	}
	f.end(ctx, refusal(mail.NotSent, "The peer "+target.String()+" never took the message, so it was not delivered. It is safe to send it "+
		"again."))
}

// Settles the delivery as the receipt says once it ended, otherwise reads its receipt on
func (f *follow) settleOr(ctx context.Context, target peers.Target, receipt mail.Receipt) {
	if mail.Ended(receipt.Status) {
		f.settleAs(ctx, receipt)
		return
	}
	f.attend(ctx, target)
}
