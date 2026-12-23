package server

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Refers registers the @-reference expander for incoming user messages.
func (a *Agent) Refers(host *references.References) {
	a.references = host
}

// refer expands @-references in user messages before sending, returning updated text, attachment records, or an error if oversized.
func (a *Agent) refer(ctx context.Context, r *run, settings *config.Config, session *sessionsv1.Session, env *tools.Env, route provider.Route,
	q queued) (string, []*sessionsv1.Attachment, error) {
	if q.text == "" || q.notice || q.hidden || q.compact != nil || r.subagent() != nil {
		return q.text, nil, nil
	}
	written := cmp.Or(q.display, q.text)
	// Exclude chat gateway context headers when scanning for @-references.
	if q.chat {
		written = q.typed
	}
	added, attached, err := a.attachReferences(ctx, r, settings, session, env, route, written)
	if err != nil || added == "" {
		return q.text, attached, err
	}
	return strings.TrimSpace(q.text + "\n\n" + added), attached, nil
}

// referSteers attaches @-reference expansion for mid-turn steers until the returned cleanup runs.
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

// attachReferences expands @-references in written, notifies the user of failures or size warnings, and returns attachment metadata.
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
		a.warn(r, strings.Join(told, "\n\n"))
	}
	return expansion.Added, attached, nil
}
