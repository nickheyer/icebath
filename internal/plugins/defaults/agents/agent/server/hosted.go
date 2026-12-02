package server

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What the session of a turn does for a provider that runs a turn of its own, such as the Codex app: its commands and actions decided by
// the turn's approvals as the agent's own would be, its questions asked as the clarify tool asks them, and the person's guidance handed over
// as it comes, stored in the session as the agent's next step would store it
func (a *Agent) hosting(r *run, env *tools.Env, store sessions.Store) *provider.Session {
	return &provider.Session{
		Folder: env.Cwd,
		Command: func(ctx context.Context, command string) (bool, error) {
			if env.Command == nil {
				return false, errors.New("Nothing decides the commands of this session, so the command did not run.")
			}
			verdict := env.Command(ctx, command, false)
			if verdict.Refusal != nil {
				return verdict.User, verdict.Refusal
			}
			return verdict.User, nil
		},
		Approve: func(ctx context.Context, action provider.Action) error {
			if env.Gate == nil {
				return errors.New("Nothing decides the actions of this session, so the action did not go ahead.")
			}
			edits := make([]tools.Edit, len(action.Edits))
			for i, edit := range action.Edits {
				edits[i] = tools.Edit{Path: edit.Path, Before: edit.Before, After: edit.After}
			}
			return env.Gate(ctx, tools.Gate{Key: action.Key, Description: action.Description, Target: action.Target, Edits: edits})
		},
		Ask: func(ctx context.Context, questions []provider.Question) (map[string][]string, error) {
			if env.Clarify == nil {
				return nil, errors.New("Nobody answers questions in this session, so the questions went unanswered.")
			}
			asked := make([]tools.Question, len(questions))
			for i, q := range questions {
				text := strings.TrimSpace(q.Text)
				if header := strings.TrimSpace(q.Header); header != "" && !strings.HasPrefix(text, header) {
					text = header + ": " + text
				}
				asked[i] = tools.Question{ID: q.ID, Text: text, Choices: q.Choices, MultiSelect: q.Many, Secret: q.Secret}
			}
			reply, err := env.Clarify(ctx, asked)
			if err != nil {
				return nil, err
			}
			return reply.Answers, nil
		},
		Guidance: func(context.Context) ([]string, error) {
			delivered, err := a.deliverSteers(store, r)
			texts := make([]string, 0, len(delivered))
			for _, message := range delivered {
				texts = append(texts, cmp.Or(message.GetSent(), message.GetText()))
			}
			return texts, err
		},
	}
}

// Takes in what a provider that runs a turn of its own tells of its steps: a step stored in the session as it comes, a line of a step
// running shown on the call it is of
func (a *Agent) stepped(r *run, event provider.StreamEvent) error {
	switch event.Kind {
	case provider.EventStep:
		if event.Message == nil {
			return nil
		}
		store, err := a.store()
		if err != nil {
			return err
		}
		r.touch("step " + cmp.Or(stepName(event.Message), "of the provider"))
		return a.append(store, r, event.Message)
	case provider.EventProgress:
		r.mu.Lock()
		defer r.mu.Unlock()
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Progress{Progress: &agentv1.Progress{ToolCallId: event.Call, Name: event.Tool,
			Message: event.Text}}})
	}
	return nil
}

// Name of the tool a step calls or answers, empty for a step of text
func stepName(message *sessionsv1.Message) string {
	if calls := message.GetToolCalls(); len(calls) > 0 {
		return calls[0].GetName()
	}
	return message.GetToolName()
}

// Takes the settings the session keeps as its own from its record, as a feature may have changed them since the last turn, such as a command
// that holds the session to another request format of its provider
func (r *run) reread(session *sessionsv1.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overrides = sessions.OverridesOf(session)
}
