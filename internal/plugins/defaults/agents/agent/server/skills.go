package server

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// The agent as the skills host sees it: what runs sessions, with no skills of its own to bring
type runner struct {
	*Agent
}

func (runner) Sources(*config.Config) []skills.Source { return nil }

// Sends the text to the model as the user's next message of the session, queued behind a reply in progress. Display is what the user typed,
// which the session's title and transcript show in place of the text
func (a *Agent) Submit(ctx context.Context, id, text, display string) error {
	return a.submit(ctx, id, queued{text: text, display: display})
}

// Queues the message behind a reply in progress, starting its turn when none runs. The user's own lets what the queue held go. What runs
// nobody types into send waits behind what is held, one a run's command line sends among it, which takes what the run asks of its turn.
// A message whose turn takes a run's settings keeps no record in the store, so a restart never sends it, or picks its turn up, without
// them: it is admitted as its turn begins. Any other is admitted as it queues, for the principal, under the request id and behind the
// member check of a room that its run gives, as a room member's reply has them, and for the run's own sender under a fresh request id
// otherwise. A member the check refuses is not admitted, and the message's turn ends with the refusal before it begins
func (a *Agent) submit(ctx context.Context, id string, message queued) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	if w := wantsOf(ctx); w != nil && message.wants == nil {
		message.wants, message.auto = w, true
	}
	// A message a command queues for its sender is written by them
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	message.author = cmp.Or(message.author, by.author)
	// A run nobody watches bounds how long the message's turn waits for a failing provider
	if u := unwatchedOf(ctx); u != nil {
		message.scope = u.scoped(message.scope)
	}
	if message.text = strings.TrimSpace(message.text); message.text == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Your message is empty. Type something to send.")
	}
	message.display = strings.TrimSpace(message.display)
	// The store is read before the run's lock
	if err := a.blocked(ctx, r); err != nil {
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
			a.notify(r, agentlaunch.Queued)
		}
		return nil
	}
	return a.kick(r)
}
