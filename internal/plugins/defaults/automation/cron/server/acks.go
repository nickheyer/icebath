package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/nickheyer/icebath/v2/internal/server"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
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
	if jobs, err := storeOf(cfg).Load(); err == nil {
		for _, job := range jobs {
			names[job.ID] = job.Title()
		}
	}
	job := ""
	if ref := request.GetJob(); ref != "" {
		jobs, err := storeOf(cfg).Load()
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
	return out, nil
}

func (s *service) Ack(ctx context.Context, request *cronv1.AckRequest) (*cronv1.AckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	i, err := s.scheduler.Ack(ctx, cfg, request.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	return &cronv1.AckResponse{Incident: incidentRecord(i, i.Job), Said: ackSaid(i)}, nil
}

// ackSaid returns the confirmation message for an acknowledged incident.
func ackSaid(i *incidents.Incident) string {
	return "Acknowledged incident " + i.ID + ". Repeated failures with the same error will not be reported. A different error opens a new incident."
}
