package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/server"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

// What the guards of the models host say of a model of the provider picked, before the pick takes effect: the picker of the app asks it
// and shows the person what it says, and hands the token on to what keeps the pick. The guards judge the kind, the model and its prices,
// so they speak whether or not the provider is ready
func (s *service) Guard(ctx context.Context, request *providerv1.GuardRequest) (*providerv1.GuardResponse, error) {
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	viewed, _ := s.credentials.View(instance, strings.TrimSpace(request.GetModel()), "", nil)
	g := s.models.Guards(ctx, cfg, models.Pick{Route: viewed.Route, Held: int(request.GetHeld()), From: strings.TrimSpace(request.GetFrom())})
	out := &providerv1.GuardResponse{Token: g.Token, Lasting: g.Lasting(), Never: len(g.Never()) > 0}
	if len(g.Warnings) == 0 {
		return out, nil
	}
	out.Title, out.Text = g.Title(), g.Text()
	if out.Never {
		out.Text = g.Refusal(g.Never(), false)
		s.models.Answered(g, models.AnsweredRefused)
	}
	for _, w := range g.Warnings {
		out.Warnings = append(out.Warnings, &providerv1.ModelWarning{Kind: w.Kind, Title: w.Title, Text: w.Text})
	}
	return out, nil
}

// Has the guards stop asking about a model of the provider, as the person answered in the picker
func (s *service) Allow(ctx context.Context, request *providerv1.AllowRequest) (*providerv1.AllowResponse, error) {
	instance, err := s.instance(ctx, request.GetProfile(), request.GetProvider())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(request.GetModel())
	if model == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the model icebath should stop asking about.")
	}
	viewed, _ := s.credentials.View(instance, model, "", nil)
	g := s.models.Guards(ctx, cfg, models.Pick{Route: viewed.Route})
	if err := s.models.Allow(cfg, g); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	s.models.Answered(g, models.AnsweredAlways)
	return &providerv1.AllowResponse{Said: "icebath won't ask about " + model + " of " + instance.Label() + " again."}, nil
}
