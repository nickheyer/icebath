package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Outcomes of a message injected into a session.
const (
	injectStarted = "started"
	injectQueued  = "queued"
	injectAbsent  = "absent"
)

// injectChars is the most characters an injected message carries.
const injectChars = 100_000

// injectedNote opens the model's copy of an injected message, so the model never reads it as something the user typed.
const injectedNote = "[Message from %s, sent into this session by an integration. The user did not type it.]"

// Inject queues text on session id for the sender named from, without a prompt typed by the user. It only reaches a session that
// runs in this process: a session that does not is never started and the message is never sent anywhere else, so the caller can
// take it to another door. A running reply is not stopped or cut short: the message waits behind it. An idle session starts a reply.
// The sender is required, and the model reads the message under the sender's name, so an injected message never passes for the
// user's own words. The caller must be allowed to write the session, as for a message it sends itself. It returns the outcome and
// the session that took the message, which differs from id after compaction continued the session.
func (a *Agent) Inject(ctx context.Context, id, text, from, display string) (string, string, error) {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "", "", connect.NewError(connect.CodeInvalidArgument, "The message is empty. Send some text to inject.")
	case utf8.RuneCountInString(text) > injectChars:
		return "", "", connect.NewError(connect.CodeInvalidArgument, "The message is too long to inject. Send at most 100,000 characters.")
	}
	author, named := tools.CleanAuthor("", from, true, 0, "")
	if !named {
		return "", "", connect.NewError(connect.CodeInvalidArgument, "Name the sender of the injected message, such as the integration "+
			"that sends it, so it is never taken for the user's own words.")
	}
	r := a.here(id)
	if r == nil {
		// Compaction continues a session under a new ID, and a sender may still hold the old one.
		if store, err := a.store(); err == nil {
			if tip, err := store.Tip(ctx, id); err == nil && tip != "" && tip != id {
				r = a.here(tip)
			}
		}
	}
	if r == nil {
		return injectAbsent, "", nil
	}
	// The gateway's key-less injection was admitted by its own rule for local sessions (localinject.go). Any other caller must be
	// allowed to write the session.
	if _, keyless := ctx.Value(keylessKey{}).(bool); !keyless {
		if err := a.writable(ctx, r.sessionID()); err != nil {
			return "", "", err
		}
	}
	// A lost turn holds the session's input until it is discarded, and an injected message must not jump it.
	if err := a.blocked(ctx, r); err != nil {
		return "", "", err
	}
	// The message waits for the session's running background work instead of cancelling it (forks.go awaitForks).
	message := queued{text: fmt.Sprintf(injectedNote, author.Name) + "\n\n" + text,
		display: cmp.Or(strings.TrimSpace(display), text), auto: true, waiting: true}
	message.author = author
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.holds(r) {
		return injectAbsent, "", nil
	}
	message = message.admitted(a.admitAs(r, message.text, message.principal, message.request, message.hosted, message.byline))
	r.push(message)
	r.publishQueue()
	if r.busy {
		return injectQueued, r.sessionID(), nil
	}
	if err := a.kick(r); err != nil {
		return "", "", err
	}
	return injectStarted, r.sessionID(), nil
}
