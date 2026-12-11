package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/server"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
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

// Command runs one slash command for a session the caller may write and returns what it came to.
func (s *service) Command(ctx context.Context, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	// A typed command carries text into a turn (/btw, /bg, /queue, /steer), so terminal paste debris goes as it does for Send.
	return s.agent.Command(ctx, r, pasted.Sanitize(request.GetLine()), request.GetKnown(), request.GetSurface())
}

// Inject queues a message on a running session of the profile for a named sender. Agent.Inject checks that the caller may write it.
func (s *service) Inject(ctx context.Context, request *agentv1.InjectRequest) (*agentv1.InjectResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	outcome, session, err := s.agent.Inject(ctx, request.GetSessionId(), request.GetText(), request.GetFrom(), request.GetDisplay())
	if err != nil {
		return nil, err
	}
	return &agentv1.InjectResponse{Outcome: outcome, SessionId: session}, nil
}

// Methods lists the methods the profile's running extensions registered.
func (s *service) Methods(ctx context.Context, request *agentv1.MethodsRequest) (*agentv1.MethodsResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if s.agent.contract.methods == nil {
		return &agentv1.MethodsResponse{}, nil
	}
	return &agentv1.MethodsResponse{Methods: s.agent.contract.methods.Methods(settings)}, nil
}

// Call runs a method an extension registered. A call that names a session acts in it, so the caller must be allowed to write that
// session of the profile, as for a message it sends.
func (s *service) Call(ctx context.Context, request *agentv1.CallRequest) (*agentv1.CallResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if session := request.GetSessionId(); session != "" {
		if err := s.agent.scoped(ctx, request.GetProfile(), session); err != nil {
			return nil, err
		}
		if err := s.agent.writable(ctx, session); err != nil {
			return nil, err
		}
	}
	if s.agent.contract.methods == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "This server runs no extensions, so no extension method can be called.")
	}
	result, err := s.agent.contract.methods.Call(ctx, settings, request.GetExtension(), request.GetMethod(), request.GetSessionId(),
		request.GetParams())
	if err != nil {
		return nil, err
	}
	return &agentv1.CallResponse{Result: result}, nil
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
	return s.agent.FollowChanges(ctx, profile, request.GetTopics(), stream.Send)
}

// Todos returns the task list of a session of the profile.
func (s *service) Todos(ctx context.Context, request *agentv1.TodosRequest) (*agentv1.TodosResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	listed, err := s.agent.Todos(ctx, request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.TodosResponse{Todos: listed}, nil
}

// Battery reports the battery of the machine this server runs on.
func (s *service) Battery(context.Context, *agentv1.BatteryRequest) (*agentv1.BatteryResponse, error) {
	return s.agent.Battery(), nil
}

// ReloadEnv reads the .env file of the profile, or of the profile the named session belongs to.
func (s *service) ReloadEnv(ctx context.Context, request *agentv1.ReloadEnvRequest) (*agentv1.ReloadEnvResponse, error) {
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
