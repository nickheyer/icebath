package server

import (
	"context"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Helper models of the session for a step of its turn, following the main model the step runs on
func (a *Agent) helpers(r *run, settings *config.Config, main provider.Route) *auxiliary.Client {
	r.mu.Lock()
	chosen := r.provider != ""
	r.mu.Unlock()
	client := &auxiliary.Client{
		Tasks:       a.auxiliary,
		Config:      settings,
		Providers:   a.providers,
		Transports:  a.transports,
		Credentials: a.credentials,
		Seat:        r.seat,
		Main:        main,
		Chosen:      chosen || settings.GetString(agentconfig.Provider) != "",
		ImageInput:  settings.GetString(agentconfig.ImageInput),
		Fallbacks:   a.chain(settings),
		Scope:       a.cacheScope(a.ctx, r),
		Used: func(task string, route provider.Route, usage provider.Usage) {
			a.countUsage(r, route, task, &usage, 0)
		},
		Waiting: r.helperWait(),
		DataUse: a.floor(r),
	}
	return client
}

// The data use limits every helper call of the session carries, as its prompt is built from the session's conversation: the union of
// those the session's stored messages ask, and for a subagent's conversation those of the session whose agent delegated its task, up the
// spawn tree, since that task was built from the delegating conversation. Empty outside a session
func (a *Agent) floor(r *run) []string {
	id := r.sessionID()
	if id == "" {
		return nil
	}
	store, err := a.store()
	if err != nil {
		a.unfloored(id, err)
		return nil
	}
	var uses []string
	for range treeHops + 1 {
		history, err := store.Messages(a.ctx, id, sessions.Model)
		if err != nil {
			a.unfloored(id, err)
			break
		}
		uses = append(uses, contexts.DataUse(history)...)
		if id = delegator(a.ctx, store, id); id == "" {
			break
		}
	}
	slices.Sort(uses)
	return slices.Compact(uses)
}

// The sorted data use limits the stored messages of the sessions ask, each with its conversation and every subagent below it (Targets)
func (a *Agent) sessionsUse(ids ...string) []string {
	store, err := a.store()
	if err != nil {
		return nil
	}
	// A unit that ends as icebath closes still records what its subagents read
	ctx := context.WithoutCancel(a.ctx)
	seen := map[string]bool{}
	var uses []string
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		below, err := store.Targets(ctx, id)
		if err != nil {
			a.unused(id, err)
			below = []string{id}
		}
		for _, each := range below {
			if seen[each] {
				continue
			}
			seen[each] = true
			history, err := store.Messages(ctx, each, sessions.Model)
			if err != nil {
				a.unused(each, err)
				continue
			}
			uses = append(uses, contexts.DataUse(history)...)
		}
	}
	slices.Sort(uses)
	return slices.Compact(uses)
}

// The data use limits of the sessions the subagents with the ids last ran in under the session's spawn tree
func (a *Agent) subagentsUse(ctx context.Context, session string, subagents []string) []string {
	lineage := a.ancestry(ctx, session)
	var ids []string
	for _, id := range subagents {
		found, err := a.childSession(ctx, session, id, lineage)
		if err != nil {
			a.unused(id, err)
			continue
		}
		if found != "" {
			ids = append(ids, found)
		}
	}
	return a.sessionsUse(ids...)
}

// Logs a session sessionsUse could not read
func (a *Agent) unused(id string, err error) {
	log.Warn().Str("session", id).Err(err).Msg("A subagent's messages could not be read, so the result of its work carries only the data use " +
		"limits read so far")
}

// The session whose agent delegated the task of the session's conversation, as the first session of its chain of summaries records it.
// Empty for a conversation no agent delegated, and while the store can't say
func delegator(ctx context.Context, store sessions.Store, id string) string {
	session, err := store.Get(ctx, id)
	if err != nil {
		return ""
	}
	if first := session.GetConversationId(); first != "" && first != id {
		if session, err = store.Get(ctx, first); err != nil {
			return ""
		}
	}
	if session.GetRelation() != sessions.RelationSubagent {
		return ""
	}
	return session.GetParentId()
}

// Logs that the messages of the session could not be read for the data use limits of its helper calls, which then carry only those their
// own prompt asks. Quiet while icebath closes, when every read ends
func (a *Agent) unfloored(id string, err error) {
	if a.ctx.Err() != nil {
		return
	}
	log.Warn().Str("session", id).Err(err).Msg("The session's messages could not be read, so its helper calls carry only the data use " +
		"limits of their own prompts")
}

// Shows the line of a helper call's wait as the session's activity, and once the call goes on takes it away only while it still shows,
// so a wait the turn or another helper showed meanwhile stays
func (r *run) helperWait() func(line string) {
	shown := ""
	return func(line string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if line == "" && r.wait != shown {
			shown = ""
			return
		}
		shown = line
		if line == r.wait {
			return
		}
		r.wait = line
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Activity{Activity: line}})
	}
}
