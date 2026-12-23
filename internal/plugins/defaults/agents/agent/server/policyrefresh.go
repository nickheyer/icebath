package server

import (
	"context"
	"fmt"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A session keeps the model, provider, accounts, speed and the other settings it started with (fixed.go), while its tools, folder
// rules, command environment, step limit and checkpoints follow its profile on every turn. Its reasoning effort is the one frozen
// setting that follows the profile the way a resumed session follows it: a session opened again takes the profile's current effort
// unless it chose its own, which stays, as its model does.

// refreshPolicy brings the frozen settings of a stored session opening again up to its profile and returns the session as stored
// afterwards, or nil when nothing moved. A session that ignores the profile's files, a session started by a scheduled job, a chat app
// or a subagent, and every setting the session chose itself keep what they have.
func (a *Agent) refreshPolicy(ctx context.Context, store sessions.Store, session *sessionsv1.Session) *sessionsv1.Session {
	overrides := sessions.OverridesOf(session)
	surface := surfaceOf(session)
	if !overrides.Settled() || overrides.Bared() || !leftBehind(surface) && surface != acp.Source ||
		session.GetRelation() == sessions.RelationSubagent {
		return nil
	}
	settings := a.profileSettings(session.GetProfile(), overrides)
	moved := map[string]any{}
	// The frozen settings a session takes from its profile again each time it opens.
	for _, key := range []string{agentconfig.ReasoningEffort} {
		if _, own := overrides.Values[key]; own || !overrides.Based(key) {
			continue
		}
		if fresh := fixedValue(settings, key); fmt.Sprint(fresh) != fmt.Sprint(overrides.Base[key]) {
			moved[key] = fresh
		}
	}
	if len(moved) == 0 {
		return nil
	}
	if _, err := store.Configure(ctx, session.GetId(), moved, nil, true); err != nil {
		log.Warn().Str("session", session.GetId()).Err(err).Msg("The session keeps the settings it had, as its profile's could not be applied")
		return nil
	}
	read, err := store.Get(ctx, session.GetId())
	if err != nil {
		return nil
	}
	return read
}
