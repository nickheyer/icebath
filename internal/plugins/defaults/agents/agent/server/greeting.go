package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
)

// Reasons a session named in a hello is not replayed.
const (
	replayNotFound = "not_found"
	replayMismatch = "profile_mismatch"
	replayInvalid  = "invalid_params"
	replayDenied   = "permission_denied"
)

// Inputs returns the calls that are the user's own hand on the session they name: sending, steering, answering a prompt, and
// stopping. Opening a window on a session is not being at it, so no read or watch is listed.
func (s *service) Inputs() []string {
	return []string{agentv1connect.AgentServiceSendProcedure, agentv1connect.AgentServiceEditProcedure,
		agentv1connect.AgentServiceSteerProcedure, agentv1connect.AgentServiceSteerQueuedProcedure,
		agentv1connect.AgentServiceEditQueuedProcedure, agentv1connect.AgentServiceReleaseQueueProcedure,
		agentv1connect.AgentServiceApproveProcedure, agentv1connect.AgentServiceDenyProcedure,
		agentv1connect.AgentServiceAnswerProcedure, agentv1connect.AgentServiceDismissProcedure,
		agentv1connect.AgentServiceConfirmProcedure, agentv1connect.AgentServiceInterruptProcedure,
		agentv1connect.AgentServiceRedirectProcedure, agentv1connect.AgentServiceStopProcedure,
		agentv1connect.AgentServiceCommandProcedure}
}

// Views returns the streams that show the session they name for as long as they stay open.
func (s *service) Views() []string {
	return []string{agentv1connect.AgentServiceWatchProcedure}
}

// Submits returns the calls that submit the user's own words to the session they name, which makes the computer the submitting window
// offers the session's own: sending, sending an edited message again, and redirecting a running turn.
func (s *service) Submits() []string {
	return []string{agentv1connect.AgentServiceSendProcedure, agentv1connect.AgentServiceEditProcedure,
		agentv1connect.AgentServiceRedirectProcedure}
}

// Offers names what the agent adds to capability negotiation: the behaviors it enforces and the prompts it may ask a window.
func (s *service) Offers() server.Offers {
	return server.Offers{
		// One window writes a session at a time, and questions arrive as one batch answered question by question.
		Features: []string{"per_session_exclusive_submit", "canonical_clarify_batch"},
		Requests: []string{"approval", "clarify", "secret"},
	}
}

// Greeting names the agent's part of a hello answer.
func (s *service) Greeting() string { return "sessions" }

// Greet answers a connecting client with what it missed in each session it names: the events after its cursor, or why the session
// was not replayed, and the prompts still waiting in those sessions. One session's problem never costs the others their answer.
func (s *service) Greet(ctx context.Context, hello server.Hello) (proto.Message, error) {
	part := &agentv1.HelloPart{}
	asked := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(hello.Watermarks)) {
		replay, resolved := s.replay(ctx, hello, id)
		part.Sessions = append(part.Sessions, replay)
		if replay.GetError() != "" {
			continue
		}
		// The prompts are read after the events, so a prompt raised meanwhile is listed even when its event was not replayed.
		open := s.agent.Events(resolved, replayCursor{sequence: replay.GetLatest(), epoch: replay.GetEpoch()})
		for _, approval := range open.GetApprovals().GetPending() {
			if key := "approval:" + approval.GetId(); !asked[key] {
				asked[key] = true
				part.OpenRequests = append(part.OpenRequests, &agentv1.OpenRequest{SessionId: resolved, Kind: "approval", Approval: approval})
			}
		}
		if questions := open.GetQuestions(); questions.GetId() != "" && !asked["questions:"+questions.GetId()] {
			asked["questions:"+questions.GetId()] = true
			part.OpenRequests = append(part.OpenRequests, &agentv1.OpenRequest{SessionId: resolved, Kind: "questions", Questions: questions})
		}
	}
	// Oldest first: approvals carry the time they stop waiting, and a question batch waits without one, so it sorts last.
	slices.SortStableFunc(part.OpenRequests, func(x, y *agentv1.OpenRequest) int {
		if x.GetApproval() == nil || y.GetApproval() == nil {
			return cmp.Compare(x.GetKind(), y.GetKind())
		}
		return x.GetApproval().GetDeadline().AsTime().Compare(y.GetApproval().GetDeadline().AsTime())
	})
	return part, nil
}

// replay returns what one session named in a hello missed after the client's cursor, along with the resolved session ID after
// following any in-profile compaction continuation.
func (s *service) replay(ctx context.Context, hello server.Hello, id string) (*agentv1.SessionReplay, string) {
	replay := &agentv1.SessionReplay{SessionId: id}
	after := hello.Watermarks[id]
	if id == "" || after < 0 {
		replay.Error = replayInvalid
		return replay, id
	}
	profile := cmp.Or(hello.Profiles[id], hello.Profile)
	settings, err := server.Profile(ctx, s.agent.config, profile)
	if err != nil {
		replay.Error = replayDenied
		return replay, id
	}
	// The hello's own map names the profile, so a connection whose ticket is for one profile is held to it here, as its requests are:
	// a sibling profile the ticket does not reach is a mismatch for that session only.
	if !server.Reaches(ctx, settings.Profile()) {
		replay.Error = replayMismatch
		return replay, id
	}
	store, err := s.agent.store()
	if err != nil {
		replay.Error = replayDenied
		return replay, id
	}
	session, err := store.Get(ctx, id)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		replay.Error = replayNotFound
		return replay, id
	case err != nil:
		replay.Error = replayDenied
		return replay, id
	case session.GetProfile() != settings.Profile():
		replay.Error = replayMismatch
		return replay, id
	}
	resolved := id
	if r := s.agent.serving(ctx, id); r != nil {
		if r.profileName() == settings.Profile() {
			resolved = r.sessionID()
		}
	} else if session.GetEndReason() == sessions.EndCompression {
		if next, crossed, err := sessionTipInProfile(ctx, store, session); err == nil && !crossed {
			resolved = next.GetId()
		}
	}
	page := s.agent.Events(resolved, replayCursor{sequence: uint64(after), epoch: hello.Epochs[id]})
	replay.Events, replay.Latest, replay.Epoch, replay.Truncated, replay.Busy = page.GetEvents(), page.GetLatest(), page.GetEpoch(),
		page.GetTruncated(), page.GetBusy()
	if replay.Truncated {
		replay.Events = nil
	}
	return replay, resolved
}

// answering is implemented by a window tracker that knows which windows answer prompts.
type answering interface {
	Answers(window string) bool
}

// answerable reports whether anything attached to r can answer a prompt. A connected window counts only when it declared that it
// answers prompts, so a window that only displays the session does not leave a prompt waiting out its deadline. Anything else
// attached, such as a code editor, answers through its own protocol. Requires r.mu.
func (a *Agent) answerable(r *run) bool {
	a.mu.Lock()
	windows := a.life.windows
	a.mu.Unlock()
	declared, ok := windows.(answering)
	for client := range r.life.clients {
		if !ok || !windows.Live(client) || declared.Answers(client) {
			return true
		}
	}
	return false
}
