package hooks

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Hook actions for gateway messages alongside Rewrite and Handled.
const (
	Skip  = "skip"
	Allow = "allow"
)

// ChatSource identifies the origin chat and sender of an incoming gateway message.
type ChatSource struct {
	Platform string `json:"platform"`
	Chat     string `json:"chat_id"`
	ChatName string `json:"chat_name"`
	// Message kind: "dm", "group", or "channel".
	ChatType string `json:"chat_type"`
	User     string `json:"user_id"`
	UserName string `json:"user_name"`
	// Thread ID and topic title inside the chat, or empty outside a thread.
	Thread string `json:"thread_id"`
	Topic  string `json:"chat_topic"`
	// Server or workspace ID containing the chat, or empty if unsupported.
	Scope string `json:"scope_id,omitempty"`
	// Profile handling the chat.
	Profile string `json:"profile"`
	// Whether the sender is another bot.
	Bot bool `json:"is_bot,omitempty"`
}

// Arriving represents an incoming gateway message before admission, allowing hooks to skip or rewrite it.
type Arriving struct {
	Platform string `json:"platform"`
	Profile  string `json:"profile_name"`
	Text     string `json:"text"`
	Message  string `json:"message_id"`
	// Message kind: "text", "command", or "voice".
	Kind string `json:"message_type"`
	// Media attachment types (for example, "image" or "voice") in attachment order.
	Media []string `json:"media_types"`
	// ID and text of the quoted message, if any.
	ReplyTo   string `json:"reply_to_message_id,omitempty"`
	ReplyText string `json:"reply_to_text,omitempty"`
	// Whether the message mentions the bot or replies to one of its messages.
	Mentioned bool       `json:"mentioned"`
	Source    ChatSource `json:"source"`
}

func (Arriving) Point() string { return PreGatewayDispatch }

// Dispatched contains the outcome of pre_gateway_dispatch hooks for an incoming message.
type Dispatched struct {
	// Whether the message was dropped and the hook's reason.
	Skip   bool
	Reason string
	// Rewritten message text when Rewritten is true.
	Text      string
	Rewritten bool
}

// PreDispatch runs pre_gateway_dispatch hooks in registration order, where the first skip, non-empty rewrite, or allow wins.
// Failed hooks are ignored.
func (h *Hooks) PreDispatch(ctx context.Context, cfg *config.Config, message Arriving) Dispatched {
	for _, r := range h.Fire(ctx, cfg, message) {
		switch strings.ToLower(strings.TrimSpace(r.Action)) {
		case Skip:
			reason := strings.TrimSpace(r.Message)
			log.Info().Str("platform", message.Platform).Str("chat", message.Source.Chat).Str("reason", reason).
				Msg("pre_gateway_dispatch hook dropped incoming gateway message")
			return Dispatched{Skip: true, Reason: reason}
		case Rewrite:
			if text, ok := r.Set["text"]; ok && strings.TrimSpace(text) != "" {
				return Dispatched{Text: text, Rewritten: true}
			}
		case Allow:
			return Dispatched{}
		}
	}
	return Dispatched{}
}

// Admitted represents an admitted gateway message before starting a session turn, allowing hooks to handle it.
type Admitted struct {
	// Routing key and target session ID for the chat.
	SessionKey string     `json:"session_key"`
	Session    string     `json:"session_id"`
	Platform   string     `json:"platform"`
	Message    string     `json:"message_id"`
	Text       string     `json:"text"`
	Source     ChatSource `json:"source"`
}

func (Admitted) Point() string { return PostGatewayAdmission }

func (a Admitted) call() string { return a.Message }

// Consumed contains the outcome of post_gateway_admission hooks.
type Consumed struct {
	// Whether a hook handled the message so the agent skips generating a reply.
	Handled bool
	// Optional reply text to send to the chat instead.
	Reply string
}

// PostAdmission runs post_gateway_admission hooks in order, where the first Handled result consumes the message.
// Failed or timed-out hooks are ignored so the message proceeds to the session.
func (h *Hooks) PostAdmission(ctx context.Context, cfg *config.Config, message Admitted) Consumed {
	for _, r := range h.Fire(ctx, cfg, message) {
		if strings.ToLower(strings.TrimSpace(r.Action)) == Handled {
			log.Info().Str("platform", message.Platform).Str("session", message.Session).
				Msg("post_gateway_admission hook handled gateway message")
			return Consumed{Handled: true, Reply: strings.TrimSpace(r.Message)}
		}
	}
	return Consumed{}
}
