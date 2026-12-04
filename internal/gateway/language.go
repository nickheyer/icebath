package gateway

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Has the chats speak the language this gives for the settings of a chat's session, the profile's choice among them, and the languages
// told of the user, such as the one the app says they use
func (g *Gateway) Speaking(speak func(cfg *config.Config, told ...string) *lang.Language) {
	g.speak = speak
}

// The language a chat speaks: the choice its session keeps, otherwise the profile's, otherwise the one the app says the user uses; English
// until the languages host hands over how
func (g *Gateway) language(ctx context.Context, cfg *config.Config, session string, person Person) *lang.Language {
	if g.speak == nil {
		return lang.English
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

// The context speaking the language of the route's chat as its session stands now, the user who wrote telling theirs: worked out again
// each time the session the chat talks to may have changed, since a session's own choice is that session's
func (g *Gateway) inLanguage(ctx context.Context, link *Link, r *route, person Person) context.Context {
	r.mu.Lock()
	current := r.Session
	r.mu.Unlock()
	return lang.With(ctx, g.language(ctx, link.Config, current, person))
}

// The language a chat of the link speaks, as the route of the chat knows its session and who wrote there last. The profile's for a chat
// with no route yet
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
