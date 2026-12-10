package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// clarify prompts the user via the Watch stream and waits up to the configured ClarifyTimeout.
func (a *Agent) clarify(ctx context.Context, r *run, questions []tools.Question) (tools.Reply, error) {
	return a.questioned(ctx, r, questions, "", a.settings(r).GetDuration(agentconfig.ClarifyTimeout))
}

// questioned publishes a question set on the Watch stream and waits until answered, dismissed, timed out, or canceled.
// Context deadlines map to TimedOut and other cancellations map to Cancelled, returning collected answers in either case.
func (a *Agent) questioned(ctx context.Context, r *run, questions []tools.Question, from string, limit time.Duration) (reply tools.Reply,
	err error) {
	set := &agentv1.Questions{Id: rand.Text(), Answers: map[string]*agentv1.Answer{}, From: from}
	var prompts []string
	for _, q := range questions {
		set.Questions = append(set.Questions, &agentv1.Question{Id: q.ID, Text: q.Text, Choices: q.Choices, MultiSelect: q.MultiSelect, Secret: q.Secret})
		prompts = append(prompts, q.Text)
	}
	// Fire human input hooks for clarify, extension, and sudo password prompts.
	sudo := len(questions) == 1 && questions[0].ID == "sudo" && questions[0].Secret
	settings := a.settings(r)
	turn := hooks.TurnOf(ctx)
	human := hooks.HumanInput{Kind: "clarify", ID: strs.Random(16), Session: r.sessionID(), SessionKey: r.sessionID(), Platform: turn.Platform,
		Prompt: masked(settings, strings.Join(prompts, "\n")), Turn: turn.ID, Call: hooks.CallOf(ctx), DataUse: turn.DataUse}
	switch {
	case from != "":
		human.Kind = "extension"
	case sudo:
		human.Kind = "sudo"
	}
	a.hooks.Fire(ctx, settings, human)
	defer func() {
		outcome := reply.Outcome
		if sudo && outcome == tools.Submitted {
			outcome = "skipped"
			if values := reply.Answers["sudo"]; len(values) > 0 && values[0] != "" {
				outcome = "provided"
			}
		}
		if sudo && outcome == tools.TimedOut {
			outcome = "timeout"
		}
		a.hooks.Fire(context.WithoutCancel(ctx), settings, hooks.HumanAnswered{HumanInput: human, Outcome: cmp.Or(outcome, "error")})
	}()
	settled := make(chan string, 1)
	r.mu.Lock()
	for from != "" && r.questions != nil {
		// Non-agent prompts wait until any active question set finishes.
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return tools.Reply{Outcome: gaveUp(ctx), Answers: map[string][]string{}}, nil
		case <-time.After(questionsWait):
		}
		r.mu.Lock()
	}
	// Replace any pending command or clarify prompt, resolving it as canceled.
	if r.questions != nil && r.picked == nil && r.settled != nil {
		select {
		case r.settled <- tools.Cancelled:
		default:
		}
	}
	r.questions, r.settled, r.picked = set, settled, nil
	r.publish(questionsEvent(set))
	r.mu.Unlock()
	var expired <-chan time.Time
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		expired = timer.C
	}
	var outcome string
	select {
	case outcome = <-settled:
	case <-expired:
		outcome = tools.TimedOut
	case <-ctx.Done():
		outcome = gaveUp(ctx)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.questions == set {
		r.questions, r.settled = nil, nil
	} else {
		// Collect any answer that arrived concurrently with timeout or replacement.
		select {
		case outcome = <-settled:
		default:
		}
	}
	// Unless newer questions replaced it, clear the displayed prompt.
	if r.questions == nil {
		r.publish(questionsEvent(&agentv1.Questions{}))
	}
	return answersOf(set, outcome), nil
}

// questionsWait is the polling interval for non-agent prompts waiting on active questions.
const questionsWait = 250 * time.Millisecond

// gaveUp maps context cancellation to TimedOut or Cancelled.
func gaveUp(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return tools.TimedOut
	}
	return tools.Cancelled
}

// answersOf converts a Questions protobuf into a tools.Reply.
func answersOf(set *agentv1.Questions, outcome string) tools.Reply {
	reply := tools.Reply{Outcome: outcome, Answers: map[string][]string{}}
	for id, answer := range set.GetAnswers() {
		reply.Answers[id] = answer.GetValues()
	}
	return reply
}

// Answer records the response to one question, skipping blank values, and completes the set once all questions are answered.
// Returns any remaining unanswered question IDs.
func (a *Agent) Answer(ctx context.Context, id, set, question string, values []string) ([]string, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := r.questions
	if pending == nil || pending.GetId() != set {
		return nil, errors.New("Those questions are no longer waiting for an answer.")
	}
	at := slices.IndexFunc(pending.GetQuestions(), func(q *agentv1.Question) bool { return q.GetId() == question })
	if at < 0 {
		return nil, fmt.Errorf("There is no question %s to answer.", question)
	}
	// Preserve whitespace in secret answers.
	secret := pending.GetQuestions()[at].GetSecret()
	answer := &agentv1.Answer{}
	for _, value := range values {
		if !secret {
			value = strings.TrimSpace(value)
		}
		if value != "" {
			answer.Values = append(answer.Values, value)
		}
	}
	pending.Answers[question] = answer
	var remaining []string
	for _, q := range pending.GetQuestions() {
		if _, ok := pending.Answers[q.GetId()]; !ok {
			remaining = append(remaining, q.GetId())
		}
	}
	if len(remaining) > 0 {
		r.publish(questionsEvent(pending))
		return remaining, nil
	}
	if r.picked != nil {
		a.pickedAnswer(ctx, r, answer.GetValues())
		return nil, nil
	}
	// Refresh automatic fast-mode activity because the user responded.
	a.present(r)
	r.settled <- tools.Submitted
	r.questions, r.settled = nil, nil
	return nil, nil
}

// Dismiss cancels the active question set while keeping any answers already recorded.
func (a *Agent) Dismiss(ctx context.Context, id, set string) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.questions == nil || r.questions.GetId() != set {
		return errors.New("Those questions are no longer waiting for an answer.")
	}
	if r.picked != nil {
		a.pickedAnswer(ctx, r, nil)
		return nil
	}
	r.settled <- tools.Cancelled
	r.questions, r.settled = nil, nil
	return nil
}

// questionsEvent clones set for Watch subscribers while masking secret answer values.
func questionsEvent(set *agentv1.Questions) *agentv1.WatchResponse {
	shown := proto.CloneOf(set)
	for _, q := range shown.GetQuestions() {
		if answer := shown.GetAnswers()[q.GetId()]; q.GetSecret() && answer != nil && len(answer.GetValues()) > 0 {
			shown.Answers[q.GetId()] = &agentv1.Answer{Values: []string{"secret"}}
		}
	}
	return &agentv1.WatchResponse{Event: &agentv1.WatchResponse_Questions{Questions: shown}}
}

func (s *service) Answer(ctx context.Context, request *agentv1.AnswerRequest) (*agentv1.AnswerResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	remaining, err := s.agent.Answer(ctx, request.GetSessionId(), request.GetId(), request.GetQuestionId(), request.GetAnswer().GetValues())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.AnswerResponse{Remaining: remaining}, nil
}

func (s *service) Dismiss(ctx context.Context, request *agentv1.DismissRequest) (*agentv1.DismissResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.agent.Dismiss(ctx, request.GetSessionId(), request.GetId()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.DismissResponse{}, nil
}
