package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	skillsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
)

// secretStream tracks one active Secrets stream for cancellation on capability downgrade.
type secretStream struct {
	cancel context.CancelFunc
}

// Offers declares the secret request capability for capability negotiation.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestSecret}}
}

// acceptsSecrets reports whether window may be sent skill secret requests.
func (s *service) acceptsSecrets(window string) bool {
	return s.windows.Accepts(window, server.RequestSecret)
}

// trackSecretStream records cancel under window until the returned cleanup function runs.
func (s *service) trackSecretStream(window string, cancel context.CancelFunc) func() {
	entry := &secretStream{cancel: cancel}
	s.secretsMu.Lock()
	if s.secretStreams == nil {
		s.secretStreams = map[string]map[*secretStream]struct{}{}
	}
	if s.secretStreams[window] == nil {
		s.secretStreams[window] = map[*secretStream]struct{}{}
	}
	s.secretStreams[window][entry] = struct{}{}
	s.secretsMu.Unlock()
	return func() {
		s.secretsMu.Lock()
		if group := s.secretStreams[window]; group != nil {
			delete(group, entry)
			if len(group) == 0 {
				delete(s.secretStreams, window)
			}
		}
		s.secretsMu.Unlock()
	}
}

// CapabilitiesChanged ends the secret streams of a window that stopped accepting skill secret requests. The prompts stay open for the
// other windows that show them.
func (s *service) CapabilitiesChanged(window string) {
	if s.acceptsSecrets(window) {
		return
	}
	s.secretsMu.Lock()
	var cancels []context.CancelFunc
	for entry := range s.secretStreams[window] {
		cancels = append(cancels, entry.cancel)
	}
	s.secretsMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Secrets streams open and incoming skill secret prompts for the requested profile until the client disconnects, also sending
// the IDs of prompts that settle so clients can dismiss them.
func (s *service) Secrets(ctx context.Context, request *skillsv1.SecretsRequest, out skillsv1connect.SkillsServiceSecretsServerStream) error {
	cfg, err := s.profile(ctx, request.GetScope())
	if err != nil {
		return err
	}
	window := server.WindowID(ctx)
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The stream is tracked before the window is checked, so a window that drops the request kind in between still ends it.
	defer s.trackSecretStream(window, cancel)()
	if !s.acceptsSecrets(window) {
		return connect.NewError(connect.CodeFailedPrecondition, "This window did not declare support for secret requests.")
	}
	events, stop := s.skills.SecretAsks(cfg.Profile(), request.GetShown())
	defer stop()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-streamCtx.Done():
			return nil
		case event, open := <-events:
			if !open {
				return nil
			}
			if event.Settled == "" && !s.acceptsSecrets(window) {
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

// AnswerSecret delivers a value, or an empty value to skip, to an open skill secret prompt, once per request ID.
func (s *service) AnswerSecret(ctx context.Context, request *skillsv1.AnswerSecretRequest) (*skillsv1.AnswerSecretResponse, error) {
	cfg, err := s.profile(ctx, request.GetScope())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), request.GetId())
	return s.secretAnswers.Once(ctx, scope, request.GetRequestId(), func() (*skillsv1.AnswerSecretResponse, error) {
		if !s.acceptsSecrets(server.WindowID(ctx)) {
			return &skillsv1.AnswerSecretResponse{Gone: true}, nil
		}
		return &skillsv1.AnswerSecretResponse{Gone: !s.skills.AnswerSecret(cfg.Profile(), request.GetId(), request.GetValue())}, nil
	})
}
