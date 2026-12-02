package gateway

import (
	"cmp"
	"context"
	"strings"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most of a message's first line that names the thread started for it
const threadTitle = 80

// Where the talk a message begins goes on, and the name of the thread the host started for it, empty when it started none. In a chat of
// several people that is a thread under the message, where the profile has the app answer in threads, the app starts them and the chat
// is not one the profile keeps free of them. In a chat of one person it is a thread made for the talk, on an app with threads in such
// chats whose connection says the profile wants that; a command is answered where it was written
func (g *Gateway) threaded(ctx context.Context, link *Link, message Message) (Chat, string) {
	chat := message.Chat
	name := link.Platform.Name
	if chat.Thread != "" || message.Press != nil || message.Stop || message.ID == "" {
		return chat, ""
	}
	conn, err := link.connection()
	if err != nil {
		return chat, ""
	}
	threader, ok := conn.(Threader)
	if !ok {
		return chat, ""
	}
	word, rest := command(message.Text)
	several := chat.Kind == Group || chat.Kind == Channel
	if several {
		if !link.Config.GetBool(gatewayconfig.AutoThread(name)) {
			return chat, ""
		}
		for _, kept := range link.Config.GetStringSlice(gatewayconfig.NoThread(name)) {
			if kept = strings.TrimSpace(kept); kept == chat.ID || kept != "" && strings.EqualFold(strings.TrimPrefix(kept, "#"), strings.TrimPrefix(chat.Title, "#")) {
				return chat, ""
			}
		}
	} else if direct, ok := conn.(DirectThreader); !ok || word != "" || !direct.ThreadsDirect(chat) {
		return chat, ""
	}
	title := strs.Clip(strs.Line(message.Text), threadTitle)
	if strings.HasPrefix(strings.TrimSpace(message.Text), "/") {
		title = strs.Clip(strs.Line(rest), threadTitle)
	}
	if title == "" {
		title = "Chat with " + strs.Filled(message.From.Name, message.From.ID, "someone")
	}
	thread, err := threader.Thread(ctx, chat, message.ID, title)
	if err != nil || thread.Thread == "" {
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A thread could not be started, so the chat is answered in place")
		}
		return chat, ""
	}
	// The bot takes part in a thread it started, so what is written there needs it named no more
	if several {
		g.access.Engage(ctx, link.Config, name, thread.ID, thread.Thread)
	}
	return merged(chat, thread), title
}

// Names the thread a chat is in after its session, once a model or a person gave the session a title: a thread the host started, or a
// thread of a chat of one person, where each thread is a talk of its own. Each title is given once, and a connection leaves a thread
// alone that a person named
func (g *Gateway) retitle(ctx context.Context, link *Link, r *route, session *sessionsv1.Session) {
	title := strs.Line(session.GetTitle())
	if title == "" || sessions.TitleRank(cmp.Or(session.GetTitleSource(), sessions.TitleUser)) <= sessions.TitleRank(sessions.TitleDerived) {
		return
	}
	r.mu.Lock()
	chat, from := r.Chat, r.Titled
	wanted := chat.Thread != "" && (r.Threaded || chat.Kind == Direct) && r.Titled != title
	r.mu.Unlock()
	if !wanted {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	renamer, ok := conn.(Renamer)
	if !ok {
		return
	}
	// A thread the app did not rename keeps the name it had, which the next change of the session tries again
	if err := renamer.Rename(ctx, chat, from, title); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Str("thread", chat.Thread).Err(err).Msg("A thread could not be named after its session")
		return
	}
	r.mu.Lock()
	r.Titled = title
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A chat's thread could not be kept")
	}
}

// The chat as the connection knows it: a thread named by what it is called is the thread of that name, made when the chat has none
func (g *Gateway) named(ctx context.Context, link *Link, chat Chat) (Chat, error) {
	if chat.Thread == "" {
		return chat, nil
	}
	conn, err := link.connection()
	if err != nil {
		return chat, err
	}
	if topical, ok := conn.(Topical); ok {
		return topical.Topic(ctx, chat, chat.Thread)
	}
	return chat, nil
}
