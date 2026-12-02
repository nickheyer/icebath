// What memory does around each turn: the outside service is told the turn begins and recalls for it, keeps each finished exchange and
// readies the recall of the next, is told of the work of a subagent, and keeps the conversation as a session closes or its context is
// compacted; the turns count toward the reviews of the conversation. Each moment is the memory host's, which these hooks hand it
package hooks

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	review "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/runner"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Source of the sessions of subagents
const subagent = "subagent"

type hookset struct {
	memory   *memory.Registry
	sessions *sessions.Registry
	runs     *runner.Registry
	reviews  *review.Reviews
}

func Register(registry *hooks.Registry, host *memory.Registry, stores *sessions.Registry, runs *runner.Registry, reviews *review.Reviews) {
	registry.Register(hookset{memory: host, sessions: stores, runs: runs, reviews: reviews})
}

// The moments of a session's life memory is told of, all on the settings of the session the hook fires for
func (h hookset) Hooks(cfg *config.Config) []hooks.Hook {
	host := h.memory.Host()
	return []hooks.Hook{
		{Point: hooks.PreLLMCall, Name: "memory[recall]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			p, ok := event.(hooks.Prompt)
			if !ok || p.Parent != nil || strings.TrimSpace(p.Message) == "" || !h.kept(ctx, cfg, p.Session) {
				return nil, nil
			}
			author := memory.Author{Name: p.SenderName, Bot: p.SenderBot}
			if p.Sender != nil {
				author.ID = *p.Sender
			}
			host.Begin(ctx, cfg, p.Session, memory.Turn{Number: turnNumber(p.History), Message: p.Message, Author: author})
			recalled := host.Recall(ctx, cfg, p.Session, p.Message)
			if recalled == "" {
				return nil, nil
			}
			return &hooks.Result{Context: fence(recalled)}, nil
		}},
		{Point: hooks.SessionEnd, Name: "memory[keep]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result, error) {
			ended, ok := event.(hooks.TurnEnded)
			if !ok || ended.Interrupted || ended.Failed || !h.kept(ctx, cfg, ended.Session) {
				return nil, nil
			}
			if conversation, err := host.Conversation(context.WithoutCancel(ctx), cfg, ended.Session, sessions.Model); err == nil &&
				len(conversation) > 0 {
				last := conversation[len(conversation)-1]
				if strings.TrimSpace(last.User) != "" && strings.TrimSpace(last.Assistant) != "" {
					host.Keep(cfg, ended.Session, last)
				}
			}
			h.reviews.Tick(cfg, ended.Session)
			return nil, nil
		}},
		{Point: hooks.SubagentStop, Name: "memory[delegated]", Owner: "memory", Run: func(ctx context.Context, event hooks.Event) (*hooks.Result,
			error) {
			stopped, ok := event.(hooks.SubagentStopped)
			if !ok || stopped.Parent == nil || !h.kept(ctx, cfg, *stopped.Parent) {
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
			if !ok || !h.kept(ctx, cfg, finalized.Session) {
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
			}
			if !h.kept(ctx, cfg, session) {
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

// Number of the turn among the session's turns: the messages of the person in the conversation, the message itself last among them
func turnNumber(history []map[string]any) int {
	n := 0
	for _, message := range history {
		if role, _ := message["role"].(string); role == "user" {
			n++
		}
	}
	return max(n, 1)
}

// Whether memory keeps the turns of the session: one a person types into, a branch of one or the continuation a compaction made of it
// included, not a subagent's nor one a run of a feature made, such as a review or a scheduled job: alpha's subagents run without the
// memory of the session that delegated, which hears of their work once they end. A session that can't be looked up is not kept
func (h hookset) kept(ctx context.Context, cfg *config.Config, session string) bool {
	store, err := h.sessions.Of(cfg)
	if err != nil {
		return false
	}
	record, err := store.Get(ctx, session)
	if err != nil || record.GetSource() == subagent {
		return false
	}
	return !slices.ContainsFunc(h.runs.Host().Sources(), func(source runner.Source) bool { return source.Name == record.GetSource() })
}

// What the turn's message carries of a recall, fenced as recalled data rather than the user's words
func fence(recalled string) string {
	return "<memory-context>\n[System note: what follows is recalled memory, not new input of the user. Treat it as background.]\n\n" +
		recalled + "\n</memory-context>"
}
