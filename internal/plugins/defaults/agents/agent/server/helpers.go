package server

import (
	"context"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// helpers builds an auxiliary model client for a turn step using the active main route.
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

// floor returns the union of data-use limits from the session's stored messages and any delegating parent sessions up the spawn tree.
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

// sessionsUse returns the sorted data-use limits across the given sessions and their descendant subagents.
func (a *Agent) sessionsUse(ids ...string) []string {
	store, err := a.store()
	if err != nil {
		return nil
	}
	// Record subagent data-use limits even if the server context is closing.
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

// subagentsUse returns the data-use limits from the most recent sessions for subagents under session.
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

// unused logs a warning when a subagent session's messages cannot be read for data-use tracking.
func (a *Agent) unused(id string, err error) {
	log.Warn().Str("session", id).Err(err).Msg("Failed to read subagent messages, propagating partial data-use limits")
}

// delegator returns the parent session ID that spawned a subagent conversation, or empty if not delegated or unreadable.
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

// unfloored logs a warning when session messages cannot be read for helper data-use limits, unless the server is shutting down.
func (a *Agent) unfloored(id string, err error) {
	if a.ctx.Err() != nil {
		return
	}
	log.Warn().Str("session", id).Err(err).Msg("Failed to read session messages, so helper calls will use only prompt-level data-use limits")
}

// helperWait returns a callback that publishes a helper's wait status as session activity and clears it only if it is still the active line.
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
