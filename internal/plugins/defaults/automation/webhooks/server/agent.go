package server

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

// agentKey carries the session of an agent that manages webhooks through its webhook tool.
type agentKey struct{}

// ByAgent returns ctx marked as a call from the agent running in session, so a save, test, or removal made through it is held to the
// agent's limits: it reaches only webhooks an agent made, and those deliver only to the session that made them. Only in-process callers
// can mark a context, so no client can claim or shed the mark.
func ByAgent(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, agentKey{}, session)
}

// agentOf returns the session of the agent a call comes from, or "" for a person's client.
func agentOf(ctx context.Context) string {
	session, _ := ctx.Value(agentKey{}).(string)
	return session
}

// agentReaches refuses an agent's change, test, or removal of a webhook that a person or a plugin made.
func agentReaches(by string, hook *Hook) error {
	if by == "" || hook == nil || hook.Agent != "" {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("Webhook %s was not made by the agent, so the agent cannot change, "+
		"test, or remove it. Manage it in /webhooks.", hook.Name))
}

// agentMay checks a webhook the agent in session by saves: a new one, or one an agent made earlier (old). An agent's webhook verifies
// one pinned signature scheme, runs the agent rather than a scheduled job with destinations of its own, and delivers only to the session
// that made it or the session saving it, so an event from outside can never reach a chat or service the agent picked. It records the
// session that made the webhook.
func agentMay(by string, old, hook *Hook, posted bool) error {
	if err := agentReaches(by, old); err != nil {
		return err
	}
	var refusal string
	switch {
	case !posted || hook.Kind != "" && hook.Kind != Signed:
		refusal = "The agent can make only signed webhooks that services post events to."
	case hook.Unsigned:
		refusal = "A webhook made by the agent must check signatures, so it cannot accept unsigned events."
	case strings.TrimSpace(hook.Scheme) == "" || strings.EqualFold(strings.TrimSpace(hook.Scheme), hooksig.Auto):
		refusal = "A webhook made by the agent must pin one signature scheme, such as generic or github, rather than accept any scheme."
	case hook.CronJob != "":
		refusal = "A webhook made by the agent cannot fire a scheduled job, because the job delivers to destinations of its own. A person " +
			"can set its job with /webhooks edit " + hook.Name + " cron_job=<job>."
	}
	if refusal != "" {
		return connect.NewError(connect.CodePermissionDenied, refusal)
	}
	made := by
	if old != nil {
		made = old.Agent
	}
	for _, address := range runner.Split(hook.Deliver) {
		if address != runner.Local && address != "session:"+by && address != "session:"+made {
			return connect.NewError(connect.CodePermissionDenied, fmt.Sprintf("A webhook made by the agent delivers only to the session that "+
				"made it, so the destination %s was refused. Use origin or leave deliver empty for that session, or use local to keep answers "+
				"in the run history.", address))
		}
	}
	hook.Agent = made
	return nil
}
