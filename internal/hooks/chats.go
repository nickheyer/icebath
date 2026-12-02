package hooks

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Answers a hook of a message of a chat app gives beside Rewrite and Handled: the message is dropped, or let on as it is
const (
	Skip  = "skip"
	Allow = "allow"
)

// The chat a message of a chat app came from and who wrote it there, by the names of the source of a session
type ChatSource struct {
	Platform string `json:"platform"`
	Chat     string `json:"chat_id"`
	ChatName string `json:"chat_name"`
	// dm, group or channel
	ChatType string `json:"chat_type"`
	User     string `json:"user_id"`
	UserName string `json:"user_name"`
	// Thread or topic inside the chat and what it is called, empty outside one
	Thread string `json:"thread_id"`
	Topic  string `json:"chat_topic"`
	// Server or workspace the chat lies in, empty on an app with none
	Scope string `json:"scope_id,omitempty"`
	// Profile that answers the chat
	Profile string `json:"profile"`
	// The writer is another bot
	Bot bool `json:"is_bot,omitempty"`
}

// A message of a chat app about to be handled, before who wrote it is let in, which a hook may drop or reword
type Arriving struct {
	Platform string `json:"platform"`
	Profile  string `json:"profile_name"`
	Text     string `json:"text"`
	Message  string `json:"message_id"`
	// text, command or voice, as what it carries says
	Kind string `json:"message_type"`
	// Kinds of the files it carries, such as image or voice, in their order
	Media []string `json:"media_types"`
	// Message it answers and what that said, empty for none
	ReplyTo   string `json:"reply_to_message_id,omitempty"`
	ReplyText string `json:"reply_to_text,omitempty"`
	// It names the bot or answers one of its messages
	Mentioned bool       `json:"mentioned"`
	Source    ChatSource `json:"source"`
}

func (Arriving) Point() string { return PreGatewayDispatch }

// What the pre_gateway_dispatch hooks made of a message
type Dispatched struct {
	// The message is dropped, and why the hook said it was
	Skip   bool
	Reason string
	// Text the message is reworded to, Rewritten saying a hook did
	Text      string
	Rewritten bool
}

// Runs the pre_gateway_dispatch hooks on a message: the first, in the order they were set, that drops it, rewords it or lets it on
// decides; a rewrite that holds no text decides nothing, and a hook that fails is passed over
func (h *Hooks) PreDispatch(ctx context.Context, cfg *config.Config, message Arriving) Dispatched {
	for _, r := range h.Fire(ctx, cfg, message) {
		switch strings.ToLower(strings.TrimSpace(r.Action)) {
		case Skip:
			reason := strings.TrimSpace(r.Message)
			log.Info().Str("platform", message.Platform).Str("chat", message.Source.Chat).Str("reason", reason).
				Msg("A hook on pre_gateway_dispatch dropped a message of a chat app")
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

// A message of a chat app let in, about to start a reply of the session its chat talks to, which a hook may take over
type Admitted struct {
	// Key of the chat and the session it talks to
	SessionKey string     `json:"session_key"`
	Session    string     `json:"session_id"`
	Platform   string     `json:"platform"`
	Message    string     `json:"message_id"`
	Text       string     `json:"text"`
	Source     ChatSource `json:"source"`
}

func (Admitted) Point() string { return PostGatewayAdmission }

func (a Admitted) call() string { return a.Message }

// What the post_gateway_admission hooks made of a message
type Consumed struct {
	// A hook handled the message itself, so no reply of the session starts
	Handled bool
	// What the chat is told in its place, empty for nothing
	Reply string
}

// Runs the post_gateway_admission hooks on a message let in: the first that says it handled the message takes it over, with what the
// chat is told; a hook that fails or runs out of time is passed over, so the message goes on to the session
func (h *Hooks) PostAdmission(ctx context.Context, cfg *config.Config, message Admitted) Consumed {
	for _, r := range h.Fire(ctx, cfg, message) {
		if strings.ToLower(strings.TrimSpace(r.Action)) == Handled {
			log.Info().Str("platform", message.Platform).Str("session", message.Session).
				Msg("A hook on post_gateway_admission handled a message of a chat app")
			return Consumed{Handled: true, Reply: strings.TrimSpace(r.Message)}
		}
	}
	return Consumed{}
}
