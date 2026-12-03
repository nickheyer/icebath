package gateway

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Takes a message of the person as the one the reply under way answers, the session following what the profile's rules for the chat say
// first: the session's id. Whether the reply may be left out, and whether it answers what was said aloud, is kept with the chat, so a
// reply found unsent later is read the same way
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
			link.Log().Warn().Str("chat", r.chat().ID).Err(err).Msg("Whether a chat's reply may be left out could not be kept")
		}
	}
	return session
}

// Has the session of the chat follow what the profile's rules for that chat say, and returns them: the instructions the agent is given
// there, with what it is told of staying silent, the skills the session loads and the model that answers. The agent is told when the
// session the chat talks to or the rules changed since it was last told, so a rule a person changes holds from the next message on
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
		// The chat is answered all the same, by what of the rules the session could take, and whoever keeps the profile hears why
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A chat's session could not follow the rules of its chat")
		g.sessions.TellIn(link.Profile(), "The rules of the chat "+strs.Filled(chat.Title, chat.ID)+" on "+link.Platform.Title+
			" could not all be followed. "+strs.Full(err.Error())+" Change them under Chat rules in /settings "+link.Platform.Name+".")
	}
	return rules
}
