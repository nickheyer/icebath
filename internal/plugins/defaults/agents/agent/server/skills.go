package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// runner adapts Agent for the skills.Registry interface.
type runner struct {
	*Agent
}

// Ships reports that the runner returns no sources of any kind, since it only submits messages for skills.
func (runner) Ships(skills.Kind) bool { return false }

func (runner) Sources(*config.Config) []skills.Source { return nil }

// Submit queues text with display as the next user message in session id.
func (a *Agent) Submit(ctx context.Context, id, text, display string) error {
	return a.submit(ctx, id, queued{text: text, display: display})
}

// submit admits and queues a user or programmatic turn message, starting the turn if idle.
func (a *Agent) submit(ctx context.Context, id string, message queued) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	if w := wantsOf(ctx); w != nil && message.wants == nil {
		message.wants, message.auto = w, true
	}
	// A wakeup the runner marked quiet stays quiet through the command that queued it, and after a restart through its admission.
	message.quiet = message.quiet || quietOf(ctx)
	message.quietWake = message.quiet
	// Attribute command-queued messages to the caller.
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	message.author = cmp.Or(message.author, by.author)
	// Bound retry waits on unwatched programmatic runs.
	if u := unwatchedOf(ctx); u != nil {
		message.scope = u.scoped(message.scope)
	}
	if message.text = strings.TrimSpace(message.text); message.text == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Your message is empty. Type something to send.")
	}
	message.display = strings.TrimSpace(message.display)
	// Check store readiness before acquiring r.mu.
	if err := a.blocked(ctx, r); err != nil {
		return err
	}
	// A skill claims the session for the surface it was sent from here, as it submits what it loaded, since it refuses itself as it
	// loads when it is turned off there (commanded). Any other command claimed it as it started, and work that is no command's
	// claims nothing.
	if err := a.claim(ctx); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !message.auto {
		r.release()
	}
	if message.wants == nil {
		message = message.admitted(a.admitAs(r, message.text, message.principal, message.request, message.hosted, message.byline))
	}
	r.push(message)
	r.publishQueue()
	if r.busy {
		r.yield.Store(true)
		if !message.auto {
			a.noteTaken(r, agentv1.NoticeKind_NOTICE_KIND_QUEUED, "")
		}
		return nil
	}
	return a.kick(r)
}
