package relay

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The record of the run of the origin among the runs of the profile, going on in an icebath of this computer or ended, and whether it goes
// on. nil when the profile keeps none
func (r *Relay) record(name, at string) (*runner.Record, bool) {
	for _, record := range r.host.Live(name) {
		if record.Source == Source && record.Origin == at {
			return &record, true
		}
	}
	for _, record := range r.host.Recent(name) {
		if record.Source == Source && record.Origin == at {
			return &record, false
		}
	}
	return nil, false
}

// Settles a delivery whose icebath went away after it launched its run: by the record of that run, followed to its end while an icebath of
// this computer still runs it and a stop asked of the delivery passed on to it. Put back to wait, or not known once its reply began, when
// its profile keeps no record of it
func (f *follow) recover(ctx context.Context) {
	r := f.relay
	d := f.delivery
	at := origin(d.ID, d.Tries)
	defer r.watchRuns(d.Target)()
	renew := time.NewTimer(renewEvery)
	defer renew.Stop()
	for {
		// Both are taken before the look, so a run that ends during it wakes the next one
		shifted, ran := r.host.Shifted(), r.runEnded()
		record, live := r.record(d.Target, at)
		switch {
		case record == nil:
			// A run the profile keeps no record of went away with its icebath
			f.settle(ctx, runner.Reply{Stopped: true, Halt: runner.HaltCut})
			return
		case !live:
			f.settle(ctx, record.Reply)
			return
		}
		select {
		case <-ctx.Done():
			f.free(ctx)
			return
		case <-f.leaving:
			f.free(ctx)
			return
		case <-shifted:
			continue
		case <-ran:
			continue
		case <-renew.C:
		}
		found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process)
		switch {
		case err != nil:
			log.Warn().Str("delivery", d.ID).Err(err).Msg("The claim on a bot message could not be renewed")
			renew.Reset(renewRetry)
		case !held:
			return
		default:
			renew.Reset(renewEvery)
			if found.Stop != "" {
				f.mu.Lock()
				f.why, f.asked = found.Stop, true
				f.mu.Unlock()
				r.host.CancelOf(d.Target, Source, at, found.Stop)
			}
		}
	}
}

// Settles the delivery by the reply its run's record keeps, or by none for a run no record is kept of
func (f *follow) settle(ctx context.Context, reply runner.Reply) {
	if found, err := f.relay.store.Delivery(context.WithoutCancel(ctx), f.delivery.ID); err == nil && found.Stop != "" {
		f.mu.Lock()
		f.why, f.asked = found.Stop, true
		f.mu.Unlock()
	}
	began := f.delivery.Status == mail.Running || reply.Text != ""
	ruled := f.judge(reply, began)
	if ruled.again {
		f.requeue(ctx, ruled.cut)
		return
	}
	f.end(ctx, ruled.end)
}

// Lets go of the claim on the delivery where it stands, for the next icebath that looks
func (f *follow) free(ctx context.Context) {
	if err := f.relay.store.Free(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process); err != nil {
		log.Debug().Str("delivery", f.delivery.ID).Err(err).Msg("The claim on a bot message was not released")
	}
}
