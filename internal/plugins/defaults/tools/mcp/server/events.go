package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/server"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
)

func (s *service) Events(ctx context.Context, request *mcpv1.EventsRequest) (*mcpv1.EventsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.events(cfg), nil
}

// EventAction pauses, resumes or removes an event subscription, or forgets a lasting approval, once per request ID.
func (s *service) EventAction(ctx context.Context, request *mcpv1.EventActionRequest) (*mcpv1.EventActionResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetRoute(), request.GetServer(), request.GetEvent())
	return s.eventActions.Once(ctx, scope, id, func() (*mcpv1.EventActionResponse, error) {
		ctx := detached(ctx, id)
		var notice string
		var err error
		switch {
		case request.GetRoute() != "":
			notice, err = s.manager.EventAction(ctx, cfg, request.GetRoute(), request.GetAction())
		case request.GetAction() == "forget":
			// Permanent approvals without an active subscription are identified by server and event.
			notice, err = s.manager.Revoke(ctx, cfg, request.GetServer(), request.GetEvent())
		default:
			err = errors.New("Specify the event subscription to update.")
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &mcpv1.EventActionResponse{Said: notice, Events: s.events(cfg)}, nil
	})
}

// events builds the profile's event subscription, permanent grant, and server-error response.
func (s *service) events(cfg *config.Config) *mcpv1.EventsResponse {
	state := s.manager.Subscriptions(cfg)
	out := &mcpv1.EventsResponse{Unreachable: s.manager.Unreachable(cfg)}
	for _, sub := range s.manager.EventsOf(cfg) {
		args, _ := json.Marshal(sub.Args)
		out.Subscriptions = append(out.Subscriptions, &mcpv1.EventSubscription{Route: sub.Route, Server: sub.Server, Event: sub.Event,
			Arguments: string(args), Instructions: sub.Instructions, Deliver: sub.Deliver, Created: instant(sub.Created),
			RefreshBefore: instant(sub.Expires), LastDelivery: instant(sub.Delivered), Deliveries: int32(sub.Deliveries),
			Failures: int32(sub.Failures), Paused: sub.Paused, Problem: sub.Problem, Tries: int32(sub.Tries), RetryAt: instant(sub.Retry),
			State: mcptools.EventState(sub), Granted: state.Granted(sub.Server, sub.Event, sub.Deliver)})
	}
	for _, grant := range state.Grants {
		out.Grants = append(out.Grants, &mcpv1.EventGrant{Server: grant.Server, Event: grant.Event, Deliver: grant.Deliver,
			ApprovedAt: instant(grant.At)})
	}
	return out
}

// instant converts at to a protobuf timestamp, returning nil for zero or permanent timestamps.
func instant(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() || at.Equal(events.Never()) {
		return nil
	}
	return timestamppb.New(at)
}
