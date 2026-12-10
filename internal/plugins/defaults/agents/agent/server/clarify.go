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

// Asks the user the clarify tool's questions on the Watch stream, and waits no longer than the settings allow
func (a *Agent) clarify(ctx context.Context, r *run, questions []tools.Question) (tools.Reply, error) {
	return a.questioned(ctx, r, questions, "", a.settings(r).GetDuration(agentconfig.ClarifyTimeout))
}

// Asks the user the questions on the Watch stream, marked as asked by from when someone other than the agent asks. It waits until each
// question is answered, the user dismisses them, the limit runs out when there is a limit, or the context ends. An ended context
// dismisses them too: its own deadline counts as the time running out, and any other end as the turn stopping. The answers locked by
// then come back either way
func (a *Agent) questioned(ctx context.Context, r *run, questions []tools.Question, from string, limit time.Duration) (reply tools.Reply,
	err error) {
	set := &agentv1.Questions{Id: rand.Text(), Answers: map[string]*agentv1.Answer{}, From: from}
	var prompts []string
	for _, q := range questions {
		set.Questions = append(set.Questions, &agentv1.Question{Id: q.ID, Text: q.Text, Choices: q.Choices, MultiSelect: q.MultiSelect, Secret: q.Secret})
		prompts = append(prompts, q.Text)
	}
	// The human input hooks hear the questions asked and how they ended: a sudo password the terminal asks for as provided or skipped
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
		// Questions another than the agent puts wait for those the session waits on already
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return tools.Reply{Outcome: gaveUp(ctx), Answers: map[string][]string{}}, nil
		case <-time.After(questionsWait):
		}
		r.mu.Lock()
	}
	// The questions replace one a command asked, which goes unanswered, and of others waiting, which end as dismissed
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
		// Settled by the user just as the wait ended, or replaced by newer questions
		select {
		case outcome = <-settled:
		default:
		}
	}
	// Newer questions stay shown, and when no questions wait the shown questions are cleared
	if r.questions == nil {
		r.publish(questionsEvent(&agentv1.Questions{}))
	}
	return answersOf(set, outcome), nil
}

// How often questions another than the agent puts look whether those the session waits on are over
const questionsWait = 250 * time.Millisecond

// How questions ended when the context ended: its own deadline counts as the time running out, and any other end as the asker giving up
func gaveUp(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return tools.TimedOut
	}
	return tools.Cancelled
}

// The result of a question set: how it ended, and the answers locked by then
func answersOf(set *agentv1.Questions, outcome string) tools.Reply {
	reply := tools.Reply{Outcome: outcome, Answers: map[string][]string{}}
	for id, answer := range set.GetAnswers() {
		reply.Answers[id] = answer.GetValues()
	}
	return reply
}

// Locks the answer to one question in the set, skipping the question when every value is blank, and settles the set when it was the last
// question waiting. The clarify tool then hears the outcome, and for the question a command asked, the command continues with the answer
// in the request's language. Returns the questions still waiting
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
	// A secret, such as a password or a code, is kept exactly as typed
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
	// The user is at the keyboard, so the window of automatic speed runs its length again
	a.present(r)
	r.settled <- tools.Submitted
	r.questions, r.settled = nil, nil
	return nil, nil
}

// Dismisses the set's questions, keeping the answers locked so far. A command that asked a question does nothing more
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

// Event with the current questions, a copy a watcher can send while answers come in. The answer to a secret is never sent, only the fact
// that it was given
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
