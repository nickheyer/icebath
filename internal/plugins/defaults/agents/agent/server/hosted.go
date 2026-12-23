package server

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// hosting builds a provider.Session bridging approvals, clarification prompts, and user steers for self-hosted providers.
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
			// The provider runs the command in its own process, which starts in no shell state this session's commands left.
			verdict := env.Command(ctx, command, cmp.Or(cwd, env.Cwd), false, "")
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

// stepped persists steps and publishes progress events emitted by a self-hosted provider.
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
		r.touch("step " + cmp.Or(stepName(event.Message), "from provider"))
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

// ran records completed tool calls and modified file paths from a self-hosted provider step without firing pre-execution hooks.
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
	// Resolve relative paths against folder to match file tool normalization.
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
	// Record parent directories of modified files as worked checkouts.
	if record := a.worked(r, folder); record != nil {
		dirs := make([]string, 0, len(paths))
		for _, path := range paths {
			dirs = append(dirs, filepath.Dir(path))
		}
		record(dirs)
	}
}

// stepName returns the tool name called or answered by message, or empty for text-only steps.
func stepName(message *sessionsv1.Message) string {
	if calls := message.GetToolCalls(); len(calls) > 0 {
		return calls[0].GetName()
	}
	return message.GetToolName()
}

// reread refreshes session overrides from the stored session record.
func (r *run) reread(session *sessionsv1.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.overrides = sessions.OverridesOf(session)
}
