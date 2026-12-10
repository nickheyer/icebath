package relay

import (
	"context"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a caller waits for a delivery to end in one call
const MostWait = 10 * time.Minute

// The delivery of a message the author writes to the bot: under a new id, sent to the bot of this icebath, or to the bot of the peer, which
// words it on its side. A message of a bot of this icebath or of a peer put under its name and handle, one of a person of another icebath
// under where it came from, and one of a person of this icebath as it is written, as though typed in the Bot Session
func Compose(from mail.Author, to roster.Bot, message string) mail.Mail {
	m := mail.Mail{ID: mail.NewID(), Author: from, Category: mail.Message, Message: message, Text: message}
	if to.Peer != "" {
		m.Peer, m.Bot = to.Peer, to.There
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

// Handle of a bot, or of the profile a user wrote on, of another icebath as the bot a message of it goes to reads it: the peer and the
// handle there, or the handle on an icebath the profile does not know, which can't be messaged back
func Sender(from mail.Author) string {
	if from.Origin != "" {
		return from.Origin + "/" + from.Handle
	}
	return from.Handle + " on an icebath this profile does not know"
}

// Admits the delivery under its queue wait and the loop guard of the Bot Session it goes into, and has the relay take it up at once: the
// delivery as it stands, and whether it was kept already under its id
func (r *Relay) Send(ctx context.Context, m mail.Mail) (mail.Delivery, bool, error) {
	if m.ID == "" {
		m.ID = mail.NewID()
	}
	if m.Wait == 0 && m.Category == mail.Message && (m.Author.Kind == mail.FromBot || m.Author.Kind == mail.FromPeer) {
		m.Wait = r.queueWait(m.Target)
	}
	d, replayed, err := r.store.Admit(ctx, m, r.guard(m.Target))
	if err == nil && d.Status == mail.Queued {
		r.Wake()
	}
	return d, replayed, err
}

// Stops the delivery, saying why: one that waits and was never given to its bot is cancelled at once, with what goes back to the bot that
// sent it. Any other is stopped by the icebath that follows it, its run here or in another icebath stopped at once
func (r *Relay) Cancel(ctx context.Context, id, why string) (mail.Delivery, error) {
	found, err := r.store.Delivery(ctx, id)
	if err != nil || mail.Ended(found.Status) {
		return found, err
	}
	end := mail.End{Status: mail.Cancelled, Reason: mail.Stopped, Error: why}
	f := newFollow(r, found)
	d, cancelled, err := r.store.Ask(ctx, id, why, f.answerOf(end))
	if errors.Is(err, mail.ErrStale) {
		// Taken up meanwhile: asked as one being followed
		d, cancelled, err = r.store.Ask(ctx, id, why, nil)
	}
	if err != nil {
		return d, err
	}
	switch {
	case cancelled:
		f.tell(d)
	case d.Peer == "" && d.Run != "":
		r.host.CancelOf(d.Target, Source, origin(d.ID, d.Tries), why)
	}
	r.Wake()
	return d, nil
}

// Sends a delivery that did not get through again, under a new id: one refused, failed, stopped or of an outcome not known
func (r *Relay) Resend(ctx context.Context, id string) (mail.Delivery, error) {
	found, err := r.store.Delivery(ctx, id)
	if err != nil {
		return mail.Delivery{}, err
	}
	switch {
	case !mail.Ended(found.Status):
		return mail.Delivery{}, errors.New("That message is still on its way. Stop it first to send it again.")
	case found.Status == mail.Settled:
		return mail.Delivery{}, errors.New("That message was answered, so it is not sent again. Send a new one.")
	case found.Category == mail.Answer || found.Category == mail.Note:
		return mail.Delivery{}, errors.New("An answer goes back once, so it is not sent again.")
	case found.Author.Kind == mail.FromPeer:
		return mail.Delivery{}, errors.New("A message from a bot on another icebath can only be resent by that icebath.")
	}
	again := found.Mail
	again.ID, again.Wait = mail.NewID(), 0
	d, _, err := r.Send(ctx, again)
	return d, err
}

// The delivery once it ended or the wait passed, whichever came first, as it stands then. Ten minutes at most
func (r *Relay) Wait(ctx context.Context, id string, wait time.Duration) (mail.Delivery, error) {
	wait = min(max(wait, 0), MostWait)
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		// Both are taken before the look, so a write of this icebath or of another during it wakes the next one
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
