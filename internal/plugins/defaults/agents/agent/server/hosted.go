package server

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What the session of a turn does for a provider that runs a turn of its own, such as the Codex app: its commands and actions decided by
// the turn's approvals as the agent's own would be, its questions asked as the clarify tool asks them, and the user's guidance handed over
// as it comes, stored in the session as the agent's next step would store it
func (a *Agent) hosting(r *run, env *tools.Env, store sessions.Store) *provider.Session {
	return &provider.Session{
		Folder: env.Cwd,
		Command: func(ctx context.Context, command, cwd string) (bool, error) {
			if env.Command == nil {
				return false, errors.New("This session has no approval handler for commands, so the command did not run.")
			}
			if cwd != "" && !filepath.IsAbs(cwd) {
				cwd = filepath.Join(env.Cwd, cwd)
			}
			verdict := env.Command(ctx, command, cmp.Or(cwd, env.Cwd), false)
			if verdict.Refusal != nil {
				return verdict.User, verdict.Refusal
			}
			return verdict.User, nil
		},
		Approve: func(ctx context.Context, action provider.Action) error {
			if env.Gate == nil {
				return errors.New("This session has no approval handler for actions, so the action did not run.")
			}
			edits := make([]tools.Edit, len(action.Edits))
			for i, edit := range action.Edits {
				edits[i] = tools.Edit{Path: edit.Path, Before: edit.Before, After: edit.After}
			}
			return env.Gate(ctx, tools.Gate{Key: action.Key, Description: action.Description, Target: action.Target, Edits: edits})
		},
		Ask: func(ctx context.Context, questions []provider.Question) (map[string][]string, error) {
			if env.Clarify == nil {
				return nil, errors.New("This session can't ask questions, so the questions were not answered.")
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

// Takes in what a provider that runs a turn of its own tells of its steps: a step stored in the session as it comes, then folded into what
// the session keeps of its calls in the turn's folder, and a line of a step running shown on the call it is of
func (a *Agent) stepped(r *run, event provider.StreamEvent, folder string) error {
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
		if err := a.append(store, r, event.Message); err != nil {
			return err
		}
		a.ran(r, event, folder)
		return nil
	case provider.EventProgress:
		r.mu.Lock()
		defer r.mu.Unlock()
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Progress{Progress: &agentv1.Progress{ToolCallId: event.Call, Name: event.Tool,
			Message: event.Text}}})
	}
	return nil
}

// Folds a step the provider ran on its own into the session as a call the agent dispatched would be: each call it made counts where the
// session's calls are counted, such as toward a review of the skills, and the files it changed are no longer taken as read. Nothing is told
// that the call is about to run, as it already ran
func (a *Agent) ran(r *run, event provider.StreamEvent, folder string) {
	if !event.Ran && len(event.Paths) == 0 {
		return
	}
	settings, session := a.settings(r), r.sessionID()
	if event.Ran {
		for _, call := range event.Message.GetToolCalls() {
			a.tools.Ran(&tools.Call{Name: call.GetName(), RawArgs: call.GetArguments(), ToolCallID: call.GetId(), SessionID: session,
				Env: &tools.Env{Config: settings, Cwd: folder}})
		}
	}
	if len(event.Paths) == 0 {
		return
	}
	// A path the provider names from the turn's folder is the file there, as the file tools keep every path whole
	paths := make([]string, 0, len(event.Paths))
	for _, path := range event.Paths {
		if path = strings.TrimSpace(path); path == "" {
			continue
		}
		if !filepath.IsAbs(path) && folder != "" {
			path = filepath.Join(folder, path)
		}
		paths = append(paths, filepath.Clean(path))
	}
	if len(paths) == 0 {
		return
	}
	a.tools.Outdated(settings, session, folder, paths)
	// The folders of the files the provider changed are checkouts the session worked in, as those of the file tools' edits are
	if record := a.worked(r, folder); record != nil {
		dirs := make([]string, 0, len(paths))
		for _, path := range paths {
			dirs = append(dirs, filepath.Dir(path))
		}
		record(dirs)
	}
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
