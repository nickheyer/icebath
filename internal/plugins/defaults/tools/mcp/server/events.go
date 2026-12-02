package server

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	mcptools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/nickheyer/icebath/v2/internal/server"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
)

func (s *service) Events(ctx context.Context, request *mcpv1.EventsRequest) (*mcpv1.EventsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.events(cfg), nil
}

func (s *service) EventAction(ctx context.Context, request *mcpv1.EventActionRequest) (*mcpv1.EventActionResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var said string
	switch {
	case request.GetRoute() != "":
		said, err = s.manager.EventAction(ctx, cfg, request.GetRoute(), request.GetAction())
	case request.GetAction() == "forget":
		// An approval for good no subscription shows, such as one whose subscription was removed since, is named by its server and event
		said, err = s.manager.Revoke(ctx, cfg, request.GetServer(), request.GetEvent())
	default:
		err = errors.New("Name the event subscription to change.")
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &mcpv1.EventActionResponse{Said: said, Events: s.events(cfg)}, nil
}

// The event subscriptions of the profile as the screens and commands show them, with the approvals for good and why servers can't deliver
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

// Instant as a message carries it, none for zero or for a grant that never ends
func instant(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() || at.Equal(events.Never) {
		return nil
	}
	return timestamppb.New(at)
}
