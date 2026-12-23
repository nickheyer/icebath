// Package conversation posts and edits the messages extensions send into the chat a session talks in.
package conversation

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// poster delivers extension messages for sessions linked to a chat through the chat gateway.
type poster struct {
	chats *gateway.Registry
}

func Register(kinds *extensions.Registry, chats *gateway.Registry) {
	kinds.Register(poster{chats: chats})
}

func (poster) Runtimes() []extensions.Runtime { return nil }
func (poster) Kinds() []extensions.Kind       { return nil }

// aim returns the chat target of a session's chat, with its thread when it has one.
func aim(app string, chat gateway.Chat) string {
	out := app + ":" + chat.ID
	if chat.Thread != "" {
		out += ":" + chat.Thread
	}
	return out
}

// PostMessage posts text into the chat session talks in. served is false for a session no chat is linked to.
func (p poster) PostMessage(ctx context.Context, cfg *config.Config, session, _, text string) (extensions.Post, bool, error) {
	gw := p.chats.Host()
	if gw == nil {
		return extensions.Post{}, false, nil
	}
	app, chat, ok := gw.Where(cfg.Profile(), session)
	if !ok {
		return extensions.Post{}, false, nil
	}
	post, err := posted(ctx, gw, cfg.Profile(), aim(app, chat), text)
	return post, true, err
}

// EditMessage replaces message's text in the chat session talks in, posting anew when the chat cannot edit, and the handle then follows the
// new message.
func (p poster) EditMessage(ctx context.Context, cfg *config.Config, session, _, message, text string) (extensions.Post, error) {
	gw := p.chats.Host()
	if gw == nil {
		return extensions.Post{}, &extensions.Refusal{Code: "unavailable", Detail: "The chat gateway is not running in this process."}
	}
	app, chat, ok := gw.Where(cfg.Profile(), session)
	if !ok {
		return extensions.Post{}, &extensions.Refusal{Code: "no_conversation", Detail: "The session no longer talks in a chat."}
	}
	target := aim(app, chat)
	_, err := gw.Carry(ctx, cfg.Profile(), gateway.Errand{Aim: target, Kind: gateway.ErrandEdit, Message: message, Text: text})
	if _, unable := errors.AsType[gateway.Unable](err); unable {
		post, err := posted(ctx, gw, cfg.Profile(), target, text)
		post.Fallback = true
		return post, err
	}
	if err != nil {
		return extensions.Post{}, err
	}
	return extensions.Post{Message: message, Edited: true}, nil
}

// posted posts text at target and returns the message the chat created first.
func posted(ctx context.Context, gw *gateway.Gateway, profile, target, text string) (extensions.Post, error) {
	carried, err := gw.Carry(ctx, profile, gateway.Errand{Aim: target, Kind: gateway.ErrandPost, Text: text})
	if err != nil {
		return extensions.Post{}, err
	}
	if len(carried.Sent) == 0 {
		return extensions.Post{}, &extensions.Refusal{Code: "send_failed", Detail: "The chat accepted the message but returned no message id."}
	}
	return extensions.Post{Message: carried.Sent[0]}, nil
}
