package gateway

import (
	"cmp"
	"context"
	"strings"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// threaded creates a thread for incoming non-command messages when auto-threading or direct-chat threading is enabled.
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
	// Pass the full message line as the thread title; platforms truncate to their own limits.
	title := strs.Line(message.Text)
	if strings.HasPrefix(strings.TrimSpace(message.Text), "/") {
		title = strs.Line(rest)
	}
	// Redact secrets and strip internal markers from the thread title.
	if title = sessions.ShownTitle(title); title == "" {
		title = sessions.ShownTitle("Chat with " + strs.Filled(message.From.Name, message.From.ID, "someone"))
	}
	title = terminal.RedactChat(link.Config, title)
	thread, err := threader.Thread(ctx, chat, message.ID, title)
	if err != nil || thread.Thread == "" {
		if err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to create thread; replying in place")
		}
		return chat, ""
	}
	// Mark host-created group threads as engaged so follow-ups do not require mentions.
	if several {
		g.access.Engage(ctx, link.Config, name, thread.ID, thread.Thread)
	}
	return merged(chat, thread), title
}

// retitle updates a host-created or direct-chat thread name to match user- or LLM-generated session titles.
func (g *Gateway) retitle(ctx context.Context, link *Link, r *route, session *sessionsv1.Session) {
	// Redact secrets in the thread title.
	title := terminal.RedactChat(link.Config, strs.Line(session.GetTitle()))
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
	// Keep the previous title on error so subsequent session updates retry.
	if err := renamer.Rename(ctx, chat, from, title); err != nil {
		link.Log().Debug().Str("chat", chat.ID).Str("thread", chat.Thread).Err(err).Msg("Failed to rename thread")
		return
	}
	r.mu.Lock()
	r.Titled = title
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save thread title")
	}
}

// named resolves named thread or topic targets via Topical when supported.
func (g *Gateway) named(ctx context.Context, link *Link, chat Chat) (Chat, error) {
	if chat.Thread == "" {
		return chat, nil
	}
	conn, err := link.connection()
	if err != nil {
		return chat, err
	}
	if topical, ok := conn.(Topical); ok {
		return topical.Topic(ctx, chat, terminal.RedactChat(link.Config, chat.Thread))
	}
	return chat, nil
}
