package server

import (
	"cmp"
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Prompt kinds reported in Withdrawn events.
const (
	promptApproval  = "approval"
	promptQuestions = "questions"
)

// Reasons a question batch stopped waiting, reported in Withdrawn events.
const (
	withdrawnAnswered  = "answered"
	withdrawnTimeout   = "timeout"
	withdrawnCancelled = "cancelled"
	withdrawnReplaced  = "replaced"
)

// withdrawnEvent builds the Watch event reporting that prompt id stopped waiting for an answer.
func withdrawnEvent(id, kind, reason string) *agentv1.WatchResponse {
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Withdrawn{Withdrawn: &agentv1.Withdrawn{Id: id, Kind: kind, Reason: reason}}}
}

// questionsEnded maps a question batch outcome to its Withdrawn event reason.
func questionsEnded(outcome string, replaced bool) string {
	switch {
	case replaced:
		return withdrawnReplaced
	case outcome == tools.Submitted:
		return withdrawnAnswered
	case outcome == tools.TimedOut:
		return withdrawnTimeout
	}
	return withdrawnCancelled
}

// prompted publishes pending approval prompts for session to r's watchers and observes each new prompt so its settlement
// is announced once with the reason it ended.
func (a *Agent) prompted(r *run, session string) {
	prompts := a.approvals.Pending(session)
	event := approvalsEvent(prompts)
	var fresh []string
	r.mu.Lock()
	for _, prompt := range prompts {
		if r.observed[prompt.ID] {
			continue
		}
		if r.observed == nil {
			r.observed = map[string]bool{}
		}
		r.observed[prompt.ID] = true
		fresh = append(fresh, prompt.ID)
	}
	r.publish(event)
	r.mu.Unlock()
	for _, id := range fresh {
		settled := func(reason string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.observed, id)
			r.publish(withdrawnEvent(id, promptApproval, reason))
		}
		// ObserveSettle fires immediately if the prompt settled recently. It returns false only when the prompt is unknown or
		// evicted from recent history, so clear the observation mark.
		if !a.approvals.ObserveSettle(session, id, settled) {
			r.mu.Lock()
			delete(r.observed, id)
			r.mu.Unlock()
		}
	}
}

// Acknowledge reports whether prompt (an approval or question batch) is still waiting for an answer.
func (a *Agent) Acknowledge(id, prompt string) bool {
	if prompt == "" {
		return false
	}
	session := id
	r := a.serving(cmp.Or(a.ctx, context.Background()), id)
	if r != nil {
		session = r.sessionID()
		r.mu.Lock()
		asked := r.questions != nil && r.questions.GetId() == prompt
		r.mu.Unlock()
		if asked {
			return true
		}
	}
	return a.approvals.Ack(session, prompt)
}

func (s *service) Acknowledge(ctx context.Context, request *agentv1.AcknowledgeRequest) (*agentv1.AcknowledgeResponse, error) {
	if request.GetId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the prompt ID to acknowledge.")
	}
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.AcknowledgeResponse{Pending: s.agent.Acknowledge(id, request.GetId())}, nil
}
