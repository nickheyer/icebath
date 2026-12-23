package gateway

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Speaking sets the language resolver used for chat session settings and user-facing notices.
func (g *Gateway) Speaking(speak func(cfg *config.Config, told ...string) *lang.Language) {
	g.speak = speak
}

// language resolves the active language for session and person, falling back to the profile language or English.
func (g *Gateway) language(ctx context.Context, cfg *config.Config, session string, person Person) *lang.Language {
	if g.speak == nil {
		return lang.English()
	}
	if session != "" {
		if store, err := g.store(cfg); err == nil {
			if record, err := store.Get(ctx, session); err == nil {
				cfg = sessions.Settings(cfg, record)
			}
		}
	}
	if person.Language != "" {
		return g.speak(cfg, person.Language)
	}
	return g.speak(cfg)
}

// inLanguage attaches the route's resolved language to ctx based on its current session and sender.
func (g *Gateway) inLanguage(ctx context.Context, link *Link, r *route, person Person) context.Context {
	r.mu.Lock()
	current := r.Session
	r.mu.Unlock()
	return lang.With(ctx, g.language(ctx, link.Config, current, person))
}

// chatLanguage resolves the language for chat using its active route if any, otherwise the profile default.
func (g *Gateway) chatLanguage(ctx context.Context, link *Link, chat Chat) *lang.Language {
	for _, r := range g.known(link) {
		r.mu.Lock()
		same, session, user := r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread, r.Session, r.User
		r.mu.Unlock()
		if same {
			return g.language(ctx, link.Config, session, user)
		}
	}
	return g.language(ctx, link.Config, "", Person{})
}
