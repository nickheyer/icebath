package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/server"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
)

// Guard evaluates model guard warnings and confirmations for a selected provider and model.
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
	// Guard the ID SetPrimary stores, so the confirmation token matches it.
	viewed.Route.Model = s.models.ListedID(ctx, cfg, viewed.Route)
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
	out.Answers = guardAnswers(out, strings.TrimSpace(request.GetSetting()) != "")
	return out, nil
}

// guardAnswers returns the answers a caller may offer to the warnings of response. A pick the guards never allow can only be swapped
// for another model. A pick saved to a setting is used without anyone attending, so it is allowed for good or not at all. A switch of
// one session's model may be allowed once, and for good when the warnings let the user stop them.
func guardAnswers(response *providerv1.GuardResponse, setting bool) []providerv1.GuardAnswer {
	switch {
	case len(response.GetWarnings()) == 0:
		return nil
	case response.GetNever():
		return []providerv1.GuardAnswer{providerv1.GuardAnswer_GUARD_ANSWER_OTHER}
	case setting:
		return []providerv1.GuardAnswer{providerv1.GuardAnswer_GUARD_ANSWER_ALWAYS, providerv1.GuardAnswer_GUARD_ANSWER_OTHER}
	}
	answers := []providerv1.GuardAnswer{providerv1.GuardAnswer_GUARD_ANSWER_ONCE}
	if response.GetLasting() {
		answers = append(answers, providerv1.GuardAnswer_GUARD_ANSWER_ALWAYS)
	}
	return append(answers, providerv1.GuardAnswer_GUARD_ANSWER_OTHER)
}

// Allow persists a permanent confirmation so model guards stop warning about the model.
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
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the model to allow.")
	}
	viewed, _ := s.credentials.View(instance, model, "", nil)
	g := s.models.Guards(ctx, cfg, models.Pick{Route: viewed.Route})
	if err := s.models.Allow(cfg, g); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	s.models.Answered(g, models.AnsweredAlways)
	return &providerv1.AllowResponse{Said: "icebath will no longer warn about " + model + " on " + instance.Label() + "."}, nil
}
