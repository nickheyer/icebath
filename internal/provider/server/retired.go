package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// Retired lists configured models that their provider no longer serves or marks as deprecated, with suggestions from its model list.
func (s *service) Retired(ctx context.Context, request *providerv1.RetiredRequest) (*providerv1.RetiredResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &providerv1.RetiredResponse{}
	for _, retired := range s.models.Retired(ctx, cfg, request.GetRefresh()) {
		out.Models = append(out.Models, &providerv1.RetiredModel{Where: retired.Where, Key: retired.Key, Provider: retired.Route.Provider,
			ProviderTitle: retired.Label, Model: retired.Route.Model, Gone: retired.Gone, Text: retired.Text, Suggestions: retired.Suggestions,
			Named: retired.Named})
	}
	return out, nil
}

// MoveRetired changes the setting holding a retired model to another model of the same provider, keeping a list's other entries. A
// request whose request ID an earlier one carried gets that one's answer instead of finding the setting no longer holds the retired
// model, and a change that began finishes when its caller leaves.
func (s *service) MoveRetired(ctx context.Context, request *providerv1.MoveRetiredRequest) (*providerv1.MoveRetiredResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), request.GetKey(), request.GetModel())
	return s.moved.Once(ctx, scope, request.GetRequestId(), func() (*providerv1.MoveRetiredResponse, error) {
		said, err := s.models.MoveTo(context.WithoutCancel(ctx), cfg, request.GetKey(), request.GetModel(), request.GetTo())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &providerv1.MoveRetiredResponse{Said: said}, nil
	})
}
