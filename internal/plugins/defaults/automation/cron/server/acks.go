package server

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/server"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
)

// incidentRecord converts an incident into its protobuf representation.
func incidentRecord(i *incidents.Incident, name string) *cronv1.Incident {
	return &cronv1.Incident{Id: i.ID, Job: i.Job, State: i.State, Kind: i.Kind, First: stamp(i.First), Last: stamp(i.Last), Alerted: stamp(i.Alerted),
		Acked: stamp(i.Acked), Closed: stamp(i.Closed), Error: i.Error, Failures: int32(i.Failures), JobName: name}
}

func (s *service) Incidents(ctx context.Context, request *cronv1.IncidentsRequest) (*cronv1.IncidentsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	jobs, err := storeOf(cfg).Load()
	if err == nil {
		for _, job := range jobs {
			names[job.ID] = job.Title()
		}
	}
	job := ""
	if ref := request.GetJob(); ref != "" {
		if err != nil {
			return nil, err
		}
		found, err := Find(jobs, ref)
		if err != nil {
			return nil, invalid(err)
		}
		job = found.ID
	}
	out := &cronv1.IncidentsResponse{}
	for _, i := range s.scheduler.Incidents(cfg).Of(job, request.GetOpen()) {
		name := names[i.Job]
		if name == "" {
			name = i.Job
		}
		out.Incidents = append(out.Incidents, incidentRecord(i, name))
	}
	if job != "" {
		// The run ledger counts every failed run of the job, including the ones no incident still holds.
		total, latest, err := s.scheduler.FailedRuns(cfg, job)
		if err != nil {
			return nil, err
		}
		out.FailedRuns, out.LastFailedRun = int32(total), stamp(latest)
	}
	return out, nil
}

func (s *service) Ack(ctx context.Context, request *cronv1.AckRequest) (*cronv1.AckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.acked.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*cronv1.AckResponse, error) {
		i, err := s.scheduler.Ack(context.WithoutCancel(ctx), cfg, request.GetId())
		if err != nil {
			return nil, invalid(err)
		}
		name := i.Job
		if jobs, err := storeOf(cfg).Load(); err == nil {
			if found, err := Find(jobs, i.Job); err == nil {
				name = found.Title()
			}
		}
		return &cronv1.AckResponse{Incident: incidentRecord(i, name), Said: AckSaid(i)}, nil
	})
}
