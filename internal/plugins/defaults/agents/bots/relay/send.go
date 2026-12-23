package relay

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// MostWait is the maximum duration a single Wait call waits for delivery completion.
const MostWait = 10 * time.Minute

// Compose builds a mail.Mail message from author to target bot, formatting sender attribution for local deliveries
// and leaving peer and relayed deliveries raw for the receiving icebath to format.
func Compose(from mail.Author, to roster.Bot, message string) mail.Mail {
	m := mail.Mail{ID: mail.NewID(), Author: from, Category: mail.Message, Message: message, Text: message}
	switch {
	case to.Peer != "":
		m.Peer, m.Bot = to.Peer, to.There
		return m
	case to.Link != "":
		m.Link, m.Bot = to.Link, to.There
		return m
	}
	m.Target = to.Profile
	switch {
	case from.Kind == mail.FromBot:
		m.Text = roster.Said(strs.Filled(from.Name, from.Handle), from.Handle, message)
	case from.Kind == mail.FromPeer:
		m.Text = roster.Said(strs.Filled(from.Name, from.Handle), Sender(from), message)
	case from.Kind == mail.FromPerson && from.Profile == "":
		m.Text = roster.Relayed(Sender(from), message)
	}
	return m
}

// Sender formats the sender's origin/handle address for remote messages, or handle@connection for a sender a client relayed.
func Sender(from mail.Author) string {
	switch {
	case from.Via != "":
		return from.Handle + "@" + from.Via
	case from.Origin != "":
		return from.Origin + "/" + from.Handle
	}
	return from.Handle + " on an unknown icebath"
}

// Send enqueues a mail message with the target profile's queue wait and loop guard settings, waking the relay immediately.
// Returns the delivery record and whether an existing delivery already used this ID.
func (r *Relay) Send(ctx context.Context, m mail.Mail) (mail.Delivery, bool, error) {
	if m.ID == "" {
		m.ID = mail.NewID()
	}
	if m.Wait == 0 && m.Category == mail.Message && (m.Author.Kind == mail.FromBot || m.Author.Kind == mail.FromPeer) {
		m.Wait = r.queueWait(m.Target)
	}
	if m.Link != "" {
		if err := r.reachable(ctx, m); err != nil {
			return mail.Delivery{}, false, err
		}
	}
	d, replayed, err := r.store.Admit(ctx, m, r.guard(m.Target))
	if err == nil && d.Status == mail.Queued {
		r.Wake()
	}
	return d, replayed, err
}

// Delivery returns the delivery for id, or mail.ErrNoDelivery.
func (r *Relay) Delivery(ctx context.Context, id string) (mail.Delivery, error) {
	return r.store.Delivery(ctx, id)
}

// Fan opens a fan-out group whose members are answered to bot's session together once they all end.
func (r *Relay) Fan(ctx context.Context, id, bot, session string) error {
	return r.store.Fan(ctx, id, bot, session)
}

// Unfan takes a delivery refused at admission out of its fan-out group.
func (r *Relay) Unfan(ctx context.Context, id string) error {
	return r.store.Unfan(ctx, id)
}

// Seal closes a fan-out group to new members.
func (r *Relay) Seal(ctx context.Context, id string) error {
	return r.store.Seal(ctx, id)
}

// Cancel stops a delivery with the given reason.
// Queued messages not yet dispatched are cancelled immediately; active deliveries are stopped by their owning process.
func (r *Relay) Cancel(ctx context.Context, id, why string) (mail.Delivery, error) {
	found, err := r.store.Delivery(ctx, id)
	if err != nil || mail.Ended(found.Status) {
		return found, err
	}
	end := mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: why}
	f := newFollow(r, found)
	d, cancelled, err := r.store.Ask(ctx, id, why, f.answerOf(end))
	if errors.Is(err, mail.ErrStale) {
		// Delivery was claimed concurrently; request cancellation through the active follower
		d, cancelled, err = r.store.Ask(ctx, id, why, nil)
	}
	if err != nil {
		return d, err
	}
	switch {
	case cancelled:
		f.tell(d)
	case d.Peer == "" && d.Link == "" && d.Run != "":
		r.host.CancelOf(d.Target, Source, origin(d.ID, d.Tries), why)
	}
	r.Wake()
	return d, nil
}

// Resend re-enqueues an undelivered, failed, cancelled, or ambiguous message under a new ID.
func (r *Relay) Resend(ctx context.Context, id string) (mail.Delivery, error) {
	found, err := r.store.Delivery(ctx, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	switch {
	case !mail.Ended(found.Status):
		return mail.Delivery{}, errors.New("That message is still in progress. Stop it first before resending.")
	case found.Status == mail.Settled:
		return mail.Delivery{}, errors.New("That message was already answered and cannot be resent. Send a new message instead.")
	case found.Category == mail.Answer || found.Category == mail.Note:
		return mail.Delivery{}, errors.New("Replies and status notes cannot be resent.")
	case found.Author.Kind == mail.FromPeer:
		return mail.Delivery{}, errors.New("Messages from remote bots can only be resent from their source icebath.")
	}
	again := found.Mail
	// A resent message is answered on its own: its old fan-out group was already answered.
	again.ID, again.Wait, again.Fan = mail.NewID(), 0, ""
	d, _, err := r.Send(ctx, again)
	return d, err
}

// Wait blocks until the delivery reaches a terminal state or wait elapses (capped at MostWait), returning the latest delivery record.
func (r *Relay) Wait(ctx context.Context, id string, wait time.Duration) (mail.Delivery, error) {
	wait = min(max(wait, 0), MostWait)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		// Subscribe before reading so concurrent writes trigger the next iteration
		stirred, shifted := r.store.Stirred(), r.host.Shifted()
		d, err := r.store.Delivery(ctx, id)
		if err != nil || mail.Ended(d.Status) || wait == 0 {
			return d, err
		}
		select {
		case <-ctx.Done():
			return d, nil
		case <-deadline.C:
			return d, nil
		case <-stirred:
		case <-shifted:
		}
	}
}
