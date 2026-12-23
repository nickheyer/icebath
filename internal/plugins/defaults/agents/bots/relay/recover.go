package relay

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Looks up an active or recent runner record for the given profile and origin, returning the record and whether it is still live.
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

// Recovers a delivery orphaned by an exited process by monitoring its runner record on this host, renewing the claim, and forwarding cancellations.
// If no record exists, completes the delivery as interrupted.
func (f *follow) recover(ctx context.Context) {
	r := f.relay
	d := f.delivery
	at := origin(d.ID, d.Tries)
	defer r.watchRuns(d.Target)()
	renew := time.NewTimer(renewEvery)
	defer renew.Stop()
	for {
		// Subscribe before checking records so state changes during inspection trigger the next iteration
		shifted, ran := r.host.Shifted(), r.runEnded()
		record, live := r.record(d.Target, at)
		switch {
		case record == nil:
			// Run disappeared with its owning process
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
		found, held, err := r.store.Renew(context.WithoutCancel(ctx), d.ID, r.process())
		switch {
		case err != nil:
			log.Warn().Str("delivery", d.ID).Err(err).Msg("Could not renew claim on bot message")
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

// Settles a recovered delivery using its runner reply.
func (f *follow) settle(ctx context.Context, reply runner.Reply) {
	if found, err := f.relay.store.Delivery(context.WithoutCancel(ctx), f.delivery.ID); err == nil && found.Stop != "" {
		f.mu.Lock()
		f.why, f.asked = found.Stop, true
		f.mu.Unlock()
	}
	began := f.delivery.Status == mail.Running || reply.Text != ""
	ruled := f.reconsider(ctx, f.judge(reply, began), reply)
	if ruled.again {
		f.requeue(ctx, ruled.cut)
		return
	}
	f.end(ctx, ruled.end)
}

// Releases the claim on the delivery without altering its status so another process can take over.
func (f *follow) free(ctx context.Context) {
	if err := f.relay.store.Free(context.WithoutCancel(ctx), f.delivery.ID, f.relay.process()); err != nil {
		log.Debug().Str("delivery", f.delivery.ID).Err(err).Msg("Could not release claim on bot message")
	}
}
