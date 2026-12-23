package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
)

// handing is the gateway's handoff verb family behind the Handoff, HandoffState, and HandoffFail RPCs.
type handing interface {
	Handoff(ctx context.Context, cfg *config.Config, session, app string) (string, error)
	Handing(ctx context.Context, cfg *config.Config, session string) (gateway.HandoffStatus, error)
	AbandonHandoff(ctx context.Context, cfg *config.Config, session, reason string) (bool, gateway.HandoffStatus, error)
}

// hander returns the gateway's handoff verbs, or an error when the host serves none.
func (s *service) hander() (handing, error) {
	if h, ok := s.gateway.(handing); ok {
		return h, nil
	}
	return nil, connect.NewError(connect.CodeUnimplemented, "Handoffs are not available in this icebath instance.")
}

// handoffStatus maps a stored handoff stage to its protobuf value.
func handoffStatus(state authority.HandoffStatus) gatewayv1.HandoffStatus {
	switch state {
	case authority.HandoffPending:
		return gatewayv1.HandoffStatus_HANDOFF_STATUS_PENDING
	case authority.HandoffRunning:
		return gatewayv1.HandoffStatus_HANDOFF_STATUS_RUNNING
	case authority.HandoffCompleted:
		return gatewayv1.HandoffStatus_HANDOFF_STATUS_COMPLETED
	case authority.HandoffFailed:
		return gatewayv1.HandoffStatus_HANDOFF_STATUS_FAILED
	}
	return gatewayv1.HandoffStatus_HANDOFF_STATUS_UNSPECIFIED
}

// handoffRefused maps a handoff verb error to a Connect error that keeps the host's sentence for the user.
func handoffRefused(err error) error {
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "That session does not exist in this profile.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// Handoff runs once per request ID, and to its end even when the caller stops waiting, so a request sent again reads its answer and the
// session is moved once.
func (s *service) Handoff(ctx context.Context, request *gatewayv1.HandoffRequest) (*gatewayv1.HandoffResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h, err := s.hander()
	if err != nil {
		return nil, err
	}
	session, app := strings.TrimSpace(request.GetSession()), strings.ToLower(strings.TrimSpace(request.GetApp()))
	if session == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the session to move.")
	}
	return s.handed.Once(ctx, cfg.Profile()+"\x00"+session, request.GetRequestId(), func() (*gatewayv1.HandoffResponse, error) {
		said, err := h.Handoff(context.WithoutCancel(ctx), cfg, session, app)
		if err != nil {
			return nil, handoffRefused(err)
		}
		response := &gatewayv1.HandoffResponse{Queued: true, Session: session, App: app, Message: said}
		if platform, ok := s.gateway.Platform(cfg, app); ok {
			response.App, response.AppTitle = platform.Name, platform.Title
			response.Home = strings.TrimSpace(cfg.GetString(gatewayconfig.Home(platform.Name)))
		}
		return response, nil
	})
}

func (s *service) HandoffState(ctx context.Context, request *gatewayv1.HandoffStateRequest) (*gatewayv1.HandoffStateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h, err := s.hander()
	if err != nil {
		return nil, err
	}
	state, err := h.Handing(ctx, cfg, strings.TrimSpace(request.GetSession()))
	if err != nil {
		return nil, handoffRefused(err)
	}
	return &gatewayv1.HandoffStateResponse{State: handoffStatus(state.State), App: state.App, Error: state.Error}, nil
}

func (s *service) HandoffFail(ctx context.Context, request *gatewayv1.HandoffFailRequest) (*gatewayv1.HandoffFailResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h, err := s.hander()
	if err != nil {
		return nil, err
	}
	failed, state, err := h.AbandonHandoff(ctx, cfg, strings.TrimSpace(request.GetSession()), request.GetError())
	if err != nil {
		return nil, handoffRefused(err)
	}
	return &gatewayv1.HandoffFailResponse{Failed: failed, State: handoffStatus(state.State)}, nil
}
