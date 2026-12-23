package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
)

// Roster lists the profile's sessions that still have subagents or background commands running.
func (s *service) Roster(ctx context.Context, request *agentv1.RosterRequest) (*agentv1.RosterResponse, error) {
	profile, err := s.agent.profileOf(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	rows, err := s.agent.Roster(ctx, profile)
	if err != nil {
		return nil, err
	}
	return &agentv1.RosterResponse{Sessions: rows}, nil
}

// Command runs one slash command (session-bound or sessionless) and returns its outcome and optional UI action, once per request ID: a
// command sent again with the same request ID in the same profile and session gets the first answer and runs nothing twice.
func (s *service) Command(ctx context.Context, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	return once(ctx, s.agent, &s.keyed.command, request.GetProfile(), request.GetRequestId(),
		[]string{strings.TrimSpace(request.GetSessionId())}, func(ctx context.Context) (*agentv1.CommandResponse, error) {
			return s.agent.runCommand(ctx, request)
		})
}

// Inject queues a message on a running session of the profile for a named sender, once per request ID. Agent.Inject checks that the
// caller may write it.
func (s *service) Inject(ctx context.Context, request *agentv1.InjectRequest) (*agentv1.InjectResponse, error) {
	return once(ctx, s.agent, &s.keyed.inject, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.InjectResponse, error) {
			id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			outcome, session, err := s.agent.Inject(ctx, id, request.GetText(), request.GetFrom(), request.GetDisplay())
			if err != nil {
				return nil, err
			}
			return &agentv1.InjectResponse{Outcome: outcome, SessionId: session}, nil
		})
}

// Methods lists the methods registered by the profile's enabled extensions, settling starting guests first.
func (s *service) Methods(ctx context.Context, request *agentv1.MethodsRequest) (*agentv1.MethodsResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if s.agent.contract.methods == nil {
		return &agentv1.MethodsResponse{}, nil
	}
	s.agent.watchExtensionMethods()
	return &agentv1.MethodsResponse{Methods: s.agent.contract.methods.Methods(ctx, settings)}, nil
}

// Call runs a method an extension registered, once per request ID. A call that names a session acts in it, so the caller must be allowed
// to write that session of the profile, as for a message it sends.
func (s *service) Call(ctx context.Context, request *agentv1.CallRequest) (*agentv1.CallResponse, error) {
	return once(ctx, s.agent, &s.keyed.call, request.GetProfile(), request.GetRequestId(),
		[]string{request.GetSessionId(), request.GetExtension(), request.GetMethod()}, func(ctx context.Context) (*agentv1.CallResponse, error) {
			settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
			if err != nil {
				return nil, err
			}
			session := request.GetSessionId()
			if session != "" {
				tip, err := s.agent.scopedTip(ctx, request.GetProfile(), session)
				if err != nil {
					return nil, err
				}
				if err := s.agent.writable(ctx, tip); err != nil {
					return nil, err
				}
				session = tip
			}
			if s.agent.contract.methods == nil {
				return nil, connect.NewError(connect.CodeUnimplemented, "This server runs no extensions, so no extension method can be called.")
			}
			s.agent.watchExtensionMethods()
			result, err := s.agent.contract.methods.Call(ctx, settings, request.GetExtension(), request.GetMethod(), session,
				request.GetParams())
			if err != nil {
				return nil, err
			}
			return &agentv1.CallResponse{Result: result}, nil
		})
}

// Changes streams change signals for one profile, or for every profile when the request names none.
func (s *service) Changes(ctx context.Context, request *agentv1.ChangesRequest, stream agentv1connect.AgentServiceChangesServerStream) error {
	profile := ""
	if request.GetProfile() != "" {
		named, err := s.agent.profileOf(ctx, request.GetProfile())
		if err != nil {
			return err
		}
		profile = named
	}
	s.agent.watchExtensionMethods()
	return s.agent.FollowChanges(ctx, profile, request.GetTopics(), stream.Send)
}

// Todos returns the task list of a session of the profile.
func (s *service) Todos(ctx context.Context, request *agentv1.TodosRequest) (*agentv1.TodosResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	listed, err := s.agent.Todos(ctx, id)
	if err != nil {
		return nil, err
	}
	return &agentv1.TodosResponse{Todos: listed}, nil
}

// Battery reports the battery of the machine this server runs on.
func (s *service) Battery(context.Context, *agentv1.BatteryRequest) (*agentv1.BatteryResponse, error) {
	return s.agent.Battery(), nil
}

// ReloadEnv reads the .env file of the profile, or of the profile the named session belongs to, once per request ID: the count of what
// changed since the last report is the first request's for a request sent again.
func (s *service) ReloadEnv(ctx context.Context, request *agentv1.ReloadEnvRequest) (*agentv1.ReloadEnvResponse, error) {
	return once(ctx, s.agent, &s.keyed.reloadEnv, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ReloadEnvResponse, error) {
			settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
			if err != nil {
				return nil, err
			}
			if session := request.GetSessionId(); session != "" {
				if err := s.agent.scoped(ctx, request.GetProfile(), session); err != nil {
					return nil, err
				}
			}
			return s.agent.ReloadEnv(settings), nil
		})
}

// SetEdits sets or clears the edit approval policy of a session the caller may write.
func (s *service) SetEdits(ctx context.Context, request *agentv1.SetEditsRequest) (*agentv1.SetEditsResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.SetEdits(ctx, r, request.GetPolicy(), request.GetClear(), request.GetRequestId(), request.ExpectedRevision)
}

// Workdir reports a session's working directory. Repairing or moving it needs write access to the session.
func (s *service) Workdir(ctx context.Context, request *agentv1.WorkdirRequest) (*agentv1.WorkdirResponse, error) {
	if request.GetHeal() || request.GetFollow() {
		r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
		if err != nil {
			return nil, err
		}
		return s.agent.Workdir(ctx, r, request.GetHeal(), request.GetFollow())
	}
	r, err := s.agent.look(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.Workdir(ctx, r, false, false)
}
