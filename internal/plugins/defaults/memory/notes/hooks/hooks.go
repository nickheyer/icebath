// What memory does around each turn: the outside service is told the turn begins and recalls for it, keeps each finished exchange and
// readies the recall of the next, is told of the work of a subagent, and keeps the session's messages as it closes or its context is
// compacted. The turns and their tool-calling model steps count toward the reviews of the session, and a turn comes before the reviews
// that share its model server. Each moment is the memory host's, which these hooks hand it
package hooks

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	review "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Why a turn ended that a pre_llm_call hook refused, as the turn's end tells it
const blocked = "blocked_by_plugin_pre_llm_call"

type hookset struct {
	memory   *memory.Registry
	sessions *sessions.Registry
	reviews  *review.Reviews
}

func Register(registry *hooks.Registry, host *memory.Registry, stores *sessions.Registry, reviews *review.Reviews) {
	registry.Register(hookset{memory: host, sessions: stores, reviews: reviews})
}

// The moments of a session's life memory is told of, all on the settings of the session the hook fires for
func (h hookset) Hooks(cfg *config.Config) []hooks.Hook {
	host := h.memory.Host()
	return []hooks.Hook{
		{Point: hooks.PreLLMCall, Name: "memory[recall]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			p, ok := event.(hooks.Prompt)
			if !ok || p.Parent != nil {
				return nil, nil
			}
			h.reviews.Preempt(ctx, cfg, p.Session)
			if strings.TrimSpace(p.Message) == "" || !h.reviews.Personal(ctx, cfg, p.Session) {
				return nil, nil
			}
			author := memory.Author{Name: p.SenderName, Bot: p.SenderBot}
			if p.Sender != nil {
				author.ID = *p.Sender
			}
			// A message a hook blocks never leaves icebath, so the service hears of the turn and recalls for it once every hook passed it
			p.Cleared(func(ctx context.Context) *hooks.Result {
				host.Begin(ctx, cfg, p.Session, memory.Turn{Number: turnNumber(p.History), Message: p.Message, Author: author, Model: p.Model,
					Previous: h.previous(ctx, cfg, p.Session)})
				fenced := memory.Fence(host.Recall(ctx, cfg, p.Session, p.Message))
				if fenced == "" {
					return nil
				}
				return &hooks.Result{Context: fenced, Message: host.Recalled(cfg, p.Session)}
			})
			return nil, nil
		}},
		{Point: hooks.PostAPIRequest, Name: "memory[iteration]", Owner: "memory", Run: func(_ context.Context, event hooks.Event) (*hooks.Result,
			error) {
			if response, ok := event.(hooks.APIResponse); ok && response.ToolCalls > 0 {
				h.reviews.Iterated(response.Session)
			}
			return nil, nil
		}},
		{Point: hooks.SessionEnd, Name: "memory[keep]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			ended, ok := event.(hooks.TurnEnded)
			if !ok || !h.reviews.Personal(ctx, cfg, ended.Session) {
				return nil, nil
			}
			// A message a hook refused never left icebath, so memory keeps nothing of its turn and no review starts for it
			answered := !ended.Interrupted && !ended.Failed && ended.Reason != blocked
			if answered {
				if conversation, err := host.Conversation(context.WithoutCancel(ctx), cfg, ended.Session, sessions.Model); err == nil &&
					len(conversation) > 0 {
					last := conversation[len(conversation)-1]
					if strings.TrimSpace(last.User) != "" && strings.TrimSpace(last.Assistant) != "" {
						host.Keep(cfg, ended.Session, last)
					}
				}
			}
			// The turn's ask goes with the turn, so a turn memory kept nothing of never has a later turn queue a recall on it
			host.Unask(ended.Session)
			h.reviews.Tick(context.WithoutCancel(ctx), cfg, ended.Session, answered)
			return nil, nil
		}},
		{Point: hooks.SubagentStop, Name: "memory[delegated]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result,
			error) {
			stopped, ok := event.(hooks.SubagentStopped)
			if !ok || stopped.Parent == nil || !h.reviews.Personal(ctx, cfg, *stopped.Parent) {
				return nil, nil
			}
			delegation := memory.Delegation{Task: stopped.Goal}
			if stopped.Summary != nil {
				delegation.Result = *stopped.Summary
			}
			if stopped.ChildSession != nil {
				delegation.Child = *stopped.ChildSession
			}
			host.Delegated(cfg, *stopped.Parent, delegation)
			return nil, nil
		}},
		{Point: hooks.SessionFinalize, Name: "memory[ended]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			finalized, ok := event.(hooks.Finalized)
			if !ok || !h.reviews.Personal(ctx, cfg, finalized.Session) {
				return nil, nil
			}
			conversation, err := host.Conversation(ctx, cfg, finalized.Session, sessions.Display)
			if err != nil {
				return nil, err
			}
			host.End(cfg, finalized.Session, conversation)
			return nil, nil
		}},
		{Point: hooks.PostCompaction, Name: "memory[compacted]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			compacted, ok := event.(hooks.Compacted)
			if !ok {
				return nil, nil
			}
			session := compacted.Session
			if compacted.Old != "" {
				session = compacted.Old
				h.reviews.Continued(compacted.Old, compacted.Session)
			}
			if !h.reviews.Personal(ctx, cfg, session) {
				return nil, nil
			}
			conversation, err := host.Conversation(ctx, cfg, session, sessions.Display)
			if err != nil {
				return nil, err
			}
			host.Compact(cfg, session, conversation)
			return nil, nil
		}},
	}
}

// Number of the turn among the session's turns: the messages of the user in the session, the message itself last among them
func turnNumber(history []map[string]any) int {
	n := 0
	for _, message := range history {
		if role, _ := message["role"].(string); role == "user" {
			n++
		}
	}
	return max(n, 1)
}

// What the user last wrote in the session before the turn's message, for a service told of each turn as it begins: read from the rows the
// session keeps, which the turn's message joins only once its pre_llm_call hooks ran, as the user wrote them, without what the turn added
// for the model
func (h hookset) previous(ctx context.Context, cfg *config.Config, session string) string {
	service, ok := h.memory.Host().Service(cfg)
	if _, starts := service.(memory.Starter); !ok || !starts {
		return ""
	}
	store, err := h.sessions.Of(cfg)
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		return ""
	}
	return previousAsk(messages)
}

// previousAsk returns the text of the last message the user wrote among the messages, empty for none: rows the session keeps from the
// transcript, such as nudges, icebath's own prompts, guidance and a message a hook held back, are passed over, a message that carries a
// summary gives what the user wrote under it and a summary alone is passed over, and memory fences come off
func previousAsk(messages []*sessionsv1.Message) string {
	for _, m := range slices.Backward(messages) {
		if m.GetRole() != sessionsv1.Role_ROLE_USER || m.GetDisplay() != "" || m.GetCategory() != "" || m.GetWithheld() != "" {
			continue
		}
		text := m.GetText()
		if contexts.IsSummary(m) {
			view := contexts.Unwrap(m)
			if view == nil {
				continue
			}
			text = contexts.Text(view)
		}
		return strings.TrimSpace(memory.Sanitize(text))
	}
	return ""
}
