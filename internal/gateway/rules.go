package gateway

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// asked records message as the active prompt for r, applies chat rules, and persists quiet/spoken flags if changed.
func (g *Gateway) asked(ctx context.Context, link *Link, r *route, agent Agent, message string, named, spoke bool) string {
	rules := g.tune(ctx, link, r, agent)
	quiet := rules.Silence == accessconfig.May || rules.Silence != accessconfig.MayNot && !named
	r.mu.Lock()
	changed := r.Quiet != quiet || r.Spoke != spoke
	r.Asked, r.Quiet, r.Spoke, r.read = message, quiet, spoke, false
	session := r.Session
	r.mu.Unlock()
	g.reached(link, r, r.chat(), message)
	if changed {
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", r.chat().ID).Err(err).Msg("Failed to save chat reply rules")
		}
	}
	return session
}

// tune resolves and applies chat rules (instructions, silence mode, skills, model, writable folders)
// to r's session whenever the session ID or resolved rules change.
func (g *Gateway) tune(ctx context.Context, link *Link, r *route, agent Agent) access.ChatRules {
	chat := r.chat()
	rules := g.access.Rules(link.Config, link.Platform.Name, chat.ID, chat.Thread, chat.Title)
	tuning := Tuning{Instructions: rules.Instructions, Skills: rules.Skills, Provider: rules.Provider, Model: rules.Model, Writable: rules.Writable}
	switch {
	case rules.Silence == accessconfig.May:
		tuning.Instructions = strings.TrimSpace(tuning.Instructions + "\n\n" + silenceAny)
	case rules.Silence == "" && (chat.Kind == Group || chat.Kind == Channel):
		tuning.Instructions = strings.TrimSpace(tuning.Instructions + "\n\n" + silenceSome)
	}
	r.mu.Lock()
	session := r.Session
	stamp := strings.Join([]string{session, tuning.Instructions, strings.Join(tuning.Skills, ","), tuning.Provider, tuning.Model,
		strings.Join(tuning.Writable, "\x01")}, "\x00")
	same := r.tuned == stamp
	r.tuned = stamp
	r.mu.Unlock()
	if same {
		return rules
	}
	if err := agent.Tune(ctx, session, tuning); err != nil {
		// Continue replying with whatever rules succeeded and notify the profile owner of partial failures.
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to apply chat rules to session")
		g.sessions.TellIn(link.Profile(), "Some chat rules for "+strs.Filled(chat.Title, chat.ID)+" on "+link.Platform.Title+
			" could not be applied. "+strs.Full(err.Error())+" Update them under Chat rules in /settings "+link.Platform.Name+".")
	}
	return rules
}
