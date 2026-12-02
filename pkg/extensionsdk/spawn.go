package extensionsdk

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A subagent the extension starts in a session
type Spawn struct {
	// What it is to do, self-contained, and the background it needs
	Goal, Context string
	// Toolsets it may use, of those the session is offered; every one a subagent may use when none
	Toolsets []string
	// Provider of the profile and model it runs on, the delegation's own placement for neither
	Provider, Model string
	// leaf, or orchestrator to let it start subagents of its own where the settings allow; leaf when empty
	Role string
	// JSON Schema its final answer must satisfy, nil for free text
	Schema map[string]any
	// Its result goes into the session too, so the agent goes on from it; to the extension alone otherwise
	Report bool
}

// A subagent the extension started, as it stands
type Spawned struct {
	// Its id, the delegation it is of, its own session while it runs, its goal, role and model
	ID, Delegation, Session, Goal, Role, Model string
	// queued, running, completed, failed, error, timeout or interrupted
	State string
	// Tool calls it started, the one it runs now and what it does
	ToolCalls   int
	Tool, Doing string
	Started     time.Time
	// It ended, and what it came to: its own final report, or why it failed
	Done           bool
	Summary, Error string
	// Its model calls, how long it ran, its tokens, and the dollars it cost, nil when not known
	APICalls      int
	Duration      time.Duration
	Input, Output int64
	Cost          *float64
}

// The subagent as the protocol tells it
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
