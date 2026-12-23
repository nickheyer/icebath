// Package hooks wires memory recall, exchange persistence, compaction, and review scheduling into session hooks.
package hooks

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	review "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Stop reason reported when a pre_llm_call hook blocks a turn.
const blocked = "blocked_by_plugin_pre_llm_call"

type hookset struct {
	memory   *memory.Registry
	sessions *sessions.Registry
	reviews  *review.Reviews
}

func Register(registry *hooks.Registry, host *memory.Registry, stores *sessions.Registry, reviews *review.Reviews) {
	registry.Register(hookset{memory: host, sessions: stores, reviews: reviews})
}

// Hooks registers memory lifecycle handlers using the session's active config.
func (h hookset) Hooks(cfg *config.Config) []hooks.Hook {
	// A hosted profile's memory lives on its sandbox, so no hook reads or writes this computer's notes or services for it.
	if memory.Hosted(cfg) {
		return nil
	}
	host := h.memory.Host()
	return []hooks.Hook{
		{Point: hooks.PreLLMCall, Name: "memory[recall]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			p, ok := event.(hooks.Prompt)
			if !ok || p.Parent != nil {
				return nil, nil
			}
			// A turn no person asked for lets the session's own review finish before it preempts it (hooks.BackgroundWait). That wait runs
			// once every hook allowed the message, on the turn's own goroutine, so it never counts against this hook's time limit.
			if _, waits := hooks.BackgroundWait(ctx); waits {
				p.Cleared(func(ctx context.Context) *hooks.Result {
					h.reviews.Preempt(ctx, cfg, p.Session)
					return nil
				})
			} else {
				h.reviews.Preempt(ctx, cfg, p.Session)
			}
			if strings.TrimSpace(p.Message) == "" || !h.reviews.Personal(ctx, cfg, p.Session) {
				return nil, nil
			}
			author := memory.Author{Name: p.SenderName, Bot: p.SenderBot}
			if p.Sender != nil {
				author.ID = *p.Sender
			}
			// Run recall only after all pre_llm_call hooks allow the message.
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
			// Skip persistence and reviews if a pre_llm_call hook blocked the message.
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
			// Clear any pending ask so skipped turns do not trigger a queued recall later.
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
		{Point: hooks.SessionDelete, Name: "memory[deleted]", Owner: "memory", Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			// A session removed for good has its review stopped. An archived one is kept, and so is its review.
			deleted, ok := event.(hooks.Deleted)
			if !ok {
				return nil, nil
			}
			switch deleted.Reason {
			case "delete", "prune", "empty_sweep":
				h.reviews.Deleted(append([]string{deleted.Session}, deleted.IDs...))
			}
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

// turnNumber counts user messages in history to determine the 1-based turn index.
func turnNumber(history []map[string]any) int {
	n := 0
	for _, message := range history {
		if role, _ := message["role"].(string); role == "user" {
			n++
		}
	}
	return max(n, 1)
}

// previous returns the user's prior message text for memory.Starter services.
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

// previousAsk returns the latest non-synthetic user message with memory fences stripped, unwrapping summaries when needed.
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
