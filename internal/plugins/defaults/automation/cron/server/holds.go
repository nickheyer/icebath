package server

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/nickheyer/icebath/v2/internal/server"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
)

// What sets the job's next run apart from its schedule, as the app shows it: the rung its ladder waits for, and the hold that holds it
func setApart(out *cronv1.Job, job *Job, hold *outages.Hold) {
	if job.Retry != nil {
		out.RetryAt, out.RetryAttempt, out.Retries = stamp(job.Retry.At), int32(job.Retry.Attempt), int32(len(outages.Rungs))
	}
	if hold != nil {
		out.HeldUntil, out.HeldBy = stamp(hold.Until), hold.Provider
	}
}

// The hold as the app shows it, with how many of the jobs it holds
func holdRecord(h *outages.Hold, held int) *cronv1.Hold {
	return &cronv1.Hold{Provider: h.Provider, Until: stamp(h.Until), Since: stamp(h.Since), Job: h.Job, Kind: h.Kind, Error: h.Error, Main: h.Main,
		Held: int32(held)}
}

// The holds on the profile's jobs now, the soonest to lift first, each with how many of the jobs it holds
func (s *service) holds(cfg *config.Config, jobs []*Job) []*cronv1.Hold {
	book, now := s.scheduler.Holds(cfg), time.Now()
	var out []*cronv1.Hold
	for _, h := range book.Active(now) {
		held := 0
		for _, job := range jobs {
			if by := holdOf(book, cfg, job, now); by != nil && by.Provider == h.Provider && job.Runnable() {
				held++
			}
		}
		out = append(out, holdRecord(h, held))
	}
	return out
}

func (s *service) Lift(ctx context.Context, request *cronv1.LiftRequest) (*cronv1.LiftResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h, err := s.scheduler.Lift(ctx, cfg, request.GetProvider())
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.LiftResponse{Hold: holdRecord(h, 0), Said: liftSaid(h)}, nil
}

// What lifting a hold did, in a sentence
func liftSaid(h *outages.Hold) string {
	return "Lifted the delay on " + h.Provider + ". Its jobs run again at the next check, and each missed run follows its catch-up setting."
}
