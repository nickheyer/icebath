package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/server"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

// activation converts an extension activation into its wire form, nil when there is none.
func activation(a *extensions.Activation) *extensionsv1.Activation {
	if a == nil {
		return nil
	}
	out := &extensionsv1.Activation{Name: a.Name, Commands: a.Commands, Hooks: a.Hooks, Apps: a.Apps, Locales: a.Locales, Skills: a.Skills,
		Tools: a.Tools, Prompts: a.Prompts, Failed: a.Failed, Notice: a.Notice}
	for _, server := range a.Servers {
		out.Servers = append(out.Servers, &extensionsv1.ActivatedServer{Name: server.Name, Connected: server.Connected, Tools: int32(server.Tools),
			Error: server.Error})
	}
	return out
}

func (s *service) UpdateAll(ctx context.Context, request *extensionsv1.UpdateAllRequest) (*extensionsv1.UpdateAllResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan := s.host.UpdateAll(ctx, cfg, request.GetApply())
	out := &extensionsv1.UpdateAllResponse{Current: int32(plan.Current)}
	if plan.Err != nil {
		out.Error = plan.Err.Error()
	}
	for _, move := range plan.Movable {
		out.Movable = append(out.Movable, &extensionsv1.PlannedUpdate{Name: move.Name, From: move.From, To: move.To, Source: move.Source})
	}
	for _, skip := range plan.Skipped {
		out.Skipped = append(out.Skipped, &extensionsv1.SkippedUpdate{Name: skip.Name, Reason: skip.Reason})
	}
	for _, done := range plan.Outcomes {
		out.Outcomes = append(out.Outcomes, &extensionsv1.UpdateOutcome{Name: done.Name, Status: done.Status, Detail: done.Detail,
			Activation: activation(done.Activation)})
	}
	return out, nil
}

// idleState converts an idle task state into its wire form.
func idleState(state extensions.IdleState) *extensionsv1.IdleTaskState {
	out := &extensionsv1.IdleTaskState{Extension: state.Extension, Task: state.Task, About: state.About, Registered: state.Registered,
		Paused: state.Paused, Runs: int32(state.Runs), Status: state.Status, Summary: state.Summary, Error: state.Error, Took: state.Took}
	if !state.Last.IsZero() {
		out.Last = timestamppb.New(state.Last)
	}
	if !state.Next.IsZero() {
		out.Next = timestamppb.New(state.Next)
	}
	return out
}

func (s *service) IdleTasks(ctx context.Context, request *extensionsv1.IdleTasksRequest) (*extensionsv1.IdleTasksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &extensionsv1.IdleTasksResponse{}
	for _, state := range s.host.IdleTasks(cfg, request.GetExtension()) {
		out.Tasks = append(out.Tasks, idleState(state))
	}
	return out, nil
}

func (s *service) PauseIdleTask(ctx context.Context, request *extensionsv1.PauseIdleTaskRequest) (*extensionsv1.IdleTaskState, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, err := s.host.PauseIdleTask(cfg, request.GetExtension(), request.GetTask(), request.GetPaused())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return idleState(state), nil
}

// signIn converts an extension sign-in state into its wire form.
func signIn(state extensions.SignInState) *extensionsv1.ExtensionSignIn {
	out := &extensionsv1.ExtensionSignIn{Extension: state.Extension, Id: state.ID, AuthorizeHost: state.AuthorizeHost, TokenHost: state.TokenHost,
		Hosts: state.Hosts, Scopes: state.Scopes, State: state.State, Detail: state.Detail}
	if !state.Expires.IsZero() {
		out.Expires = timestamppb.New(state.Expires)
	}
	return out
}

func (s *service) SignIns(ctx context.Context, request *extensionsv1.SignInsRequest) (*extensionsv1.SignInsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	states, err := s.host.SignIns(cfg, request.GetExtension())
	if err != nil {
		return nil, failed(err)
	}
	out := &extensionsv1.SignInsResponse{}
	for _, state := range states {
		out.SignIns = append(out.SignIns, signIn(state))
	}
	return out, nil
}

func (s *service) SignIn(ctx context.Context, request *extensionsv1.SignInRequest, out extensionsv1connect.ExtensionServiceSignInServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	state, err := s.host.SignIn(ctx, cfg, request.GetExtension(), request.GetId(), func(url, text string) error {
		return out.Send(&extensionsv1.SignInStep{Step: &extensionsv1.SignInStep_Open{Open: &extensionsv1.SignInOpen{Url: url, Text: text}}})
	})
	if err != nil {
		return failed(err)
	}
	return out.Send(&extensionsv1.SignInStep{Step: &extensionsv1.SignInStep_Done{Done: signIn(state)}})
}

func (s *service) RefreshSignIn(ctx context.Context, request *extensionsv1.SignInGrantRequest) (*extensionsv1.ExtensionSignIn, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, err := s.host.RefreshSignIn(ctx, cfg, request.GetExtension(), request.GetId())
	if err != nil {
		return nil, failed(err)
	}
	return signIn(state), nil
}

func (s *service) SignOut(ctx context.Context, request *extensionsv1.SignInGrantRequest) (*extensionsv1.ExtensionSignIn, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	state, err := s.host.SignOut(ctx, cfg, request.GetExtension(), request.GetId())
	if err != nil {
		return nil, failed(err)
	}
	return signIn(state), nil
}

// heard reports whether an event name matches the requested names: exact names, or prefixes ending in a dot.
func heard(names []string, name string) bool {
	if len(names) == 0 {
		return true
	}
	for _, want := range names {
		if want == name || strings.HasSuffix(want, ".") && strings.HasPrefix(name, want) {
			return true
		}
	}
	return false
}

func (s *service) Events(ctx context.Context, request *extensionsv1.EventsRequest, out extensionsv1connect.ExtensionServiceEventsServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	events, stop := s.host.Hear(cfg.Profile())
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case event := <-events:
			if !heard(request.GetNames(), event.Name) {
				continue
			}
			if err := out.Send(&extensionsv1.ExtensionEvent{Name: event.Name, Extension: event.Extension, Event: event.Event,
				Payload: event.Payload, At: timestamppb.New(event.At)}); err != nil {
				return err
			}
		}
	}
}

// presence converts catalog presence states into their wire form.
func presence(states []extensions.PresenceState) *extensionsv1.PresenceResponse {
	out := &extensionsv1.PresenceResponse{}
	for _, state := range states {
		out.Entries = append(out.Entries, &extensionsv1.Presence{Name: state.Name, Title: state.Title, Description: state.Description,
			Tier: state.Tier, Platforms: state.Platforms, State: state.State, Sentence: state.Sentence, Disclosure: state.Disclosure})
	}
	return out
}

func (s *service) Presence(ctx context.Context, request *extensionsv1.PresenceRequest) (*extensionsv1.PresenceResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return presence(s.host.Presence(ctx, cfg, request.GetNames())), nil
}

func (s *service) Onboarding(ctx context.Context, request *extensionsv1.OnboardingRequest) (*extensionsv1.PresenceResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return presence(s.host.Onboarding(ctx, cfg)), nil
}
