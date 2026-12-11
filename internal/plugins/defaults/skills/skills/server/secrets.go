package server

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
)

// Secrets streams open and incoming skill secret prompts for the requested profile until the client disconnects, also sending
// the IDs of prompts that settle so clients can dismiss them.
func (s *service) Secrets(ctx context.Context, request *skillsv1.SecretsRequest, out skillsv1connect.SkillsServiceSecretsServerStream) error {
	cfg, err := s.profile(ctx, request.GetScope())
	if err != nil {
		return err
	}
	events, stop := s.skills.SecretAsks(cfg.Profile(), request.GetShown())
	defer stop()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, open := <-events:
			if !open {
				return nil
			}
			if err := out.Send(secretEvent(event)); err != nil {
				return err
			}
		}
	}
}

// secretEvent converts a skill secret prompt event to its protobuf form.
func secretEvent(event skills.SecretEvent) *skillsv1.SecretsResponse {
	if event.Settled != "" {
		return &skillsv1.SecretsResponse{Event: &skillsv1.SecretsResponse_Settled{Settled: event.Settled}}
	}
	ask := event.Ask
	return &skillsv1.SecretsResponse{Event: &skillsv1.SecretsResponse_Ask{Ask: &skillsv1.SecretAsk{Id: ask.ID, Profile: ask.Profile,
		Session: ask.Session, Skill: ask.Skill, Variable: ask.Variable.Name, Prompt: ask.Variable.Prompt, Help: ask.Variable.Help,
		RequiredFor: ask.Variable.For, At: ask.At.UnixMilli(), Expires: ask.Expires.UnixMilli()}}}
}

// AnswerSecret delivers a value, or an empty value to skip, to an open skill secret prompt.
func (s *service) AnswerSecret(ctx context.Context, request *skillsv1.AnswerSecretRequest) (*skillsv1.AnswerSecretResponse, error) {
	cfg, err := s.profile(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	return &skillsv1.AnswerSecretResponse{Gone: !s.skills.AnswerSecret(cfg.Profile(), request.GetId(), request.GetValue())}, nil
}
