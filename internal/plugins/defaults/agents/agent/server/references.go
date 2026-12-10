package server

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Hands the agent what expands the @ references of the messages people write, through which every message reaching a turn attaches what
// its references name
func (a *Agent) Refers(host *references.References) {
	a.references = host
}

// What the @ references the user wrote in the message attach, as the turn about to send it takes them: the text the model is sent, what
// each reference attached or why it attached nothing, which the message keeps, the user told of each that failed. An error, the text as
// written and the message not sent, when what they attach takes more of the model's window than the settings let a message take.
// Notices, prompts of icebath's own, compactions and the tasks of subagents attach nothing. A command the user typed, such as /plan,
// attaches what the words they typed after it name
func (a *Agent) refer(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, env *tools.Env, route provider.Route,
	q queued) (string, []*sessionsv1.Attachment, error) {
	if q.text == "" || q.notice || q.hidden || q.compact != nil || r.subagent() != nil {
		return q.text, nil, nil
	}
	written := cmp.Or(q.display, q.text)
	// What a chat put above its user's words, such as other members' messages or the message answered, is never theirs to attach with @
	if q.chat {
		written = q.typed
	}
	added, attached, err := a.attachReferences(ctx, r, settings, session, env, route, written)
	if err != nil || added == "" {
		return q.text, attached, err
	}
	return strings.TrimSpace(q.text + "\n\n" + added), attached, nil
}

// Has the guidance the user sends while the turn runs attach what its references name as the turn's own message did, until the function
// given back is called as the turn ends
func (a *Agent) referSteers(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, env *tools.Env,
	route provider.Route) func() {
	if r.subagent() != nil {
		return func() {}
	}
	r.mu.Lock()
	r.referring = func(written string) (string, []*sessionsv1.Attachment, error) {
		return a.attachReferences(ctx, r, settings, session, env, route, written)
	}
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.referring = nil
		r.mu.Unlock()
	}
}

// What the references of the words a user wrote attach, said for the model after their message, and what each attached for the message
// to keep. The user told of each that attached nothing and of what was attached past the share of the window the settings warn at. An
// error saying why when the message is not sent
func (a *Agent) attachReferences(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, env *tools.Env,
	route provider.Route, written string) (string, []*sessionsv1.Attachment, error) {
	if a.references == nil || !a.references.Holds(settings, written) {
		return "", nil, nil
	}
	surface := platformOf(session)
	chat := false
	if a.chats != nil {
		_, chat = a.chats.Platform(settings, surface)
	}
	counter := a.counter(settings, route)
	ask := references.Ask{Config: settings, Session: r.sessionID(), Folder: session.GetDirectory(), Surface: surface, Chat: chat, Gate: env.Gate,
		Window: cmp.Or(a.window(ctx, settings, route), models.DefaultContext), Count: func(text string) int {
			if counter != nil {
				if n, exact := counter.Text(text); exact {
					return n
				}
			}
			return contexts.EstimateText(text)
		}}
	expansion := a.references.Expand(ctx, ask, written)
	attached := make([]*sessionsv1.Attachment, len(expansion.Attached))
	for i, one := range expansion.Attached {
		attached[i] = &sessionsv1.Attachment{Reference: one.Raw, Tokens: int64(one.Tokens), Failure: one.Failure}
	}
	if expansion.Refused != "" {
		return "", attached, errors.New(expansion.Refused)
	}
	var told []string
	if failures := expansion.Failures(); len(failures) > 0 {
		lead := "This reference attached nothing:"
		if len(failures) > 1 {
			lead = "These references attached nothing:"
		}
		told = append(told, lead+"\n- "+strings.Join(failures, "\n- "))
	}
	if expansion.Warning != "" {
		told = append(told, expansion.Warning)
	}
	if len(told) > 0 {
		a.tell(r, "⚠ "+strings.Join(told, "\n\n"))
	}
	return expansion.Added, attached, nil
}
