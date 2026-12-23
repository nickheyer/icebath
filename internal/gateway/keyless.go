package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// LocalInjector is implemented by an Agent that can inject a message into a session no chat is linked to (a local window or a client
// session), and name the sessions of a profile that a local client is watching right now.
type LocalInjector interface {
	InjectLocal(ctx context.Context, cfg *config.Config, session, text, from string) error
	Watched(cfg *config.Config) []string
}

// KeylessRefusal is a key-less injection that found no single session to go to. Kind is "none" or "several", for callers that limit
// how often they report the same refusal.
type KeylessRefusal struct {
	Kind, Detail string
}

func (r *KeylessRefusal) Error() string { return r.Detail }

// Keyless resolves where a message an extension injects without naming a place goes, in cfg's profile: the session the extension's
// current call serves when there is one (a tool call, hook, or command run for it), else the one local session a client is watching.
// It never guesses between several. A chat-linked session resolves to its chat (place, true) and its own ID, which the caller injects
// into like a named chat while keeping the message on that session and its sender; a local session resolves to its ID.
func (g *Gateway) Keyless(cfg *config.Config, serving string) (place Place, chat bool, session string, err error) {
	if serving != "" {
		if app, at, ok := g.Where(cfg.Profile(), serving); ok {
			platform, known := g.Platform(cfg, app)
			if !known {
				return Place{}, false, "", fmt.Errorf("The chat app of session %s is not available.", serving)
			}
			home := false
			if homeChat, homeErr := g.address(cfg, platform, ""); homeErr == nil && homeChat.ID == at.ID && homeChat.Thread == at.Thread {
				home = true
			}
			return Place{App: platform.Name, AppTitle: platform.Title, Chat: at, Home: home, Target: target(platform, at)}, true, serving, nil
		}
		return Place{}, false, serving, nil
	}
	agent, ok := g.agent()
	if !ok {
		return Place{}, false, "", ErrNoAgent
	}
	local, ok := agent.(LocalInjector)
	if !ok {
		return Place{}, false, "", &KeylessRefusal{Kind: "none", Detail: "No local session can take messages in this icebath instance."}
	}
	switch watched := local.Watched(cfg); len(watched) {
	case 0:
		return Place{}, false, "", &KeylessRefusal{Kind: "none", Detail: "No session names this message's target, and no local session " +
			"of this profile has a window open. Name a place, or inject from a call made for a session."}
	case 1:
		return Place{}, false, watched[0], nil
	default:
		return Place{}, false, "", &KeylessRefusal{Kind: "several", Detail: fmt.Sprintf("No session names this message's target, and "+
			"%d local sessions of this profile have a window open, so it was not injected. Name a place, or inject from a call made for "+
			"a session.", len(watched))}
	}
}

// InjectLocal injects text from by into a session no chat is linked to, through the agent.
func (g *Gateway) InjectLocal(ctx context.Context, cfg *config.Config, session, text, by string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("Injected message requires non-empty text.")
	}
	if g.winding() {
		return errors.New("icebath is stopping, so the message was not injected.")
	}
	// A paused profile starts no reply.
	if g.paused.holds(cfg.Profile()) {
		return fmt.Errorf("The profile %s is paused, so the message was not injected. Resume it with /unpause, then try again.", cfg.Profile())
	}
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	local, ok := agent.(LocalInjector)
	if !ok {
		return errors.New("Local sessions cannot take injected messages in this icebath instance.")
	}
	return local.InjectLocal(ctx, cfg, session, text, by)
}
