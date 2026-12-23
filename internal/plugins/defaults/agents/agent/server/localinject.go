package server

import (
	"context"
	"errors"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// keylessKey marks the context of an injection the gateway admitted for a local session by its key-less rule: the session the
// extension's call serves, or the one local session a client watches in the extension's profile.
type keylessKey struct{}

// InjectLocal injects text from an extension into a session no chat is linked to, queued like AgentService.Inject: a running reply
// is not stopped, and an idle session starts one.
func (c Chats) InjectLocal(ctx context.Context, _ *config.Config, session, text, from string) error {
	outcome, _, err := c.Agent.Inject(context.WithValue(ctx, keylessKey{}, true), session, text, from, "")
	if err == nil && outcome == injectAbsent {
		return errors.New("The session is not open in this icebath, so the message was not injected.")
	}
	return err
}

// Watched returns the sessions of cfg's profile, held in this process, that a local client such as a window or an editor is
// watching now and that no chat is linked to.
func (c Chats) Watched(cfg *config.Config) []string {
	a := c.Agent
	a.mu.Lock()
	runs := make([]*run, 0, len(a.runs))
	for _, r := range a.runs {
		runs = append(runs, r)
	}
	a.mu.Unlock()
	var out []string
	for _, r := range runs {
		r.mu.Lock()
		watched := r.profile == cfg.Profile() && len(r.life.clients) > 0 && authority.LocalSource(r.surface)
		r.mu.Unlock()
		if watched {
			out = append(out, r.sessionID())
		}
	}
	slices.Sort(out)
	return out
}
