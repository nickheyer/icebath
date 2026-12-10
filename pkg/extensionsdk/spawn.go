package extensionsdk

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Spawn configures a background subagent launched via Host.SpawnSubagent.
type Spawn struct {
	Goal, Context   string
	Toolsets        []string
	Provider, Model string
	// Role is "leaf" (default) or "orchestrator".
	Role   string
	Schema map[string]any
	// Report injects the subagent's result back into the parent session.
	Report bool
}

// Spawned describes the status and results of a spawned subagent.
type Spawned struct {
	ID, Delegation, Session, Goal, Role, Model string
	// State is queued, running, completed, failed, error, timeout, or interrupted.
	State          string
	ToolCalls      int
	Tool, Doing    string
	Started        time.Time
	Done           bool
	Summary, Error string
	APICalls       int
	Duration       time.Duration
	Input, Output  int64
	Cost           *float64
}

func spawned(s *protocolv1.Subagent) Spawned {
	out := Spawned{ID: s.GetId(), Delegation: s.GetDelegation(), Session: s.GetSession(), Goal: s.GetGoal(), Role: s.GetRole(),
		Model: s.GetModel(), State: s.GetState(), ToolCalls: int(s.GetToolCalls()), Tool: s.GetTool(), Doing: s.GetDoing(), Done: s.GetDone(),
		Summary: s.GetSummary(), Error: s.GetError(), APICalls: int(s.GetApiCalls()), Duration: time.Duration(s.GetDuration() * float64(time.Second)),
		Input: s.GetInputTokens(), Output: s.GetOutputTokens(), Cost: s.Cost}
	if s.GetStarted() > 0 {
		out.Started = time.Unix(s.GetStarted(), 0)
	}
	return out
}

func (h *host) SpawnSubagent(ctx context.Context, sessionID string, spawn Spawn) (Spawned, error) {
	request := &protocolv1.SubagentStart{Session: sessionID, Goal: spawn.Goal, Context: spawn.Context, Toolsets: spawn.Toolsets,
		Provider: spawn.Provider, Model: spawn.Model, Role: spawn.Role, Report: spawn.Report}
	if spawn.Schema != nil {
		schema, err := structpb.NewStruct(spawn.Schema)
		if err != nil {
			return Spawned{}, err
		}
		request.OutputSchema = schema
	}
	var out protocolv1.Subagent
	if err := h.request(ctx, request, &out); err != nil {
		return Spawned{}, err
	}
	return spawned(&out), nil
}

func (h *host) SubagentStatus(ctx context.Context, sessionID, id string) (Spawned, error) {
	var out protocolv1.Subagent
	if err := h.request(ctx, &protocolv1.SubagentLook{Session: sessionID, Id: id}, &out); err != nil {
		return Spawned{}, err
	}
	return spawned(&out), nil
}

func (h *host) AwaitSubagent(ctx context.Context, sessionID, id string, timeout time.Duration) (Spawned, error) {
	request := &protocolv1.SubagentWait{Session: sessionID, Id: id}
	if timeout > 0 {
		request.Timeout = durationpb.New(timeout)
	}
	var out protocolv1.Subagent
	if err := h.request(ctx, request, &out); err != nil {
		return Spawned{}, err
	}
	return spawned(&out), nil
}

func (h *host) SteerSubagent(ctx context.Context, sessionID, id, text string) (bool, string, error) {
	var out protocolv1.SubagentSteered
	if err := h.request(ctx, &protocolv1.SubagentSteer{Session: sessionID, Id: id, Text: text}, &out); err != nil {
		return false, "", err
	}
	return out.GetTaken(), out.GetReason(), nil
}

func (h *host) StopSubagent(ctx context.Context, sessionID, id string) (Spawned, error) {
	var out protocolv1.Subagent
	if err := h.request(ctx, &protocolv1.SubagentStop{Session: sessionID, Id: id}, &out); err != nil {
		return Spawned{}, err
	}
	return spawned(&out), nil
}
