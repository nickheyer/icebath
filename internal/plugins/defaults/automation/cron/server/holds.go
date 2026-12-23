package server

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
)

// setApart populates retry and provider-hold status fields on the protobuf job record.
func setApart(out *cronv1.Job, job *Job, hold *outages.Hold) {
	if job.Retry != nil {
		out.RetryAt, out.RetryAttempt, out.Retries = stamp(job.Retry.At), int32(job.Retry.Attempt), int32(job.Retry.Steps())
		out.RetryCause = job.Retry.Of()
	}
	if hold != nil {
		out.HeldUntil, out.HeldBy = stamp(hold.Until), hold.Provider
	}
}

// holdRecord converts an outage hold and its affected job count to protobuf.
func holdRecord(h *outages.Hold, held int) *cronv1.Hold {
	return &cronv1.Hold{Provider: h.Provider, Until: stamp(h.Until), Since: stamp(h.Since), Job: h.Job, Kind: h.Kind, Error: h.Error, Main: h.Main,
		Held: int32(held)}
}

// holds returns active provider holds for the profile, ordered by expiration, with affected job counts.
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
	return s.lifted.Once(ctx, cfg.Profile()+"\x00"+request.GetProvider(), request.GetRequestId(), func() (*cronv1.LiftResponse, error) {
		h, err := s.scheduler.Lift(context.WithoutCancel(ctx), cfg, request.GetProvider())
		if err != nil {
			return nil, invalid(err)
		}
		return &cronv1.LiftResponse{Hold: holdRecord(h, 0), Said: liftSaid(h)}, nil
	})
}

// liftSaid returns the confirmation message after lifting a provider delay.
func liftSaid(h *outages.Hold) string {
	return "Lifted the delay on " + h.Provider + ". Its jobs will resume at the next check, and missed runs will follow each job's catch-up setting."
}
