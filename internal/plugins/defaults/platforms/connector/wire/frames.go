package wire

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Source is the session source of an inbound event: where it was said and by whom, as the connector normalized it.
type Source struct {
	// Underlying chat app (for example "discord"), never "relay" unless the connector named none.
	Platform string
	// Conversation ID and kind ("dm", "group", "channel", "thread" or "forum"), with its name and topic when known.
	ChatID, ChatType, ChatName, ChatTopic string
	// Author ID and the name to show for them (display name, else username, else handle), plus their handle.
	UserID, UserName, Handle string
	// Thread or forum topic ID, and the parent chat when ChatID names a thread.
	ThreadID, ParentChatID string
	// Stable alternate IDs some chat apps carry (a Signal UUID, a group's internal ID).
	UserIDAlt, ChatIDAlt string
	// Scope discriminator: Discord guild, Slack workspace or Matrix server.
	ScopeID string
	// ID of the triggering message.
	MessageID string
	// Agent profile the connector routed this chat to, when it serves several from one link.
	Profile string
	// Set when the connector's auto-thread policy created the thread this event came from, with the name it gave the thread.
	AutoThread     bool
	AutoThreadName string
	// Thread the reply to this channel message will be auto-threaded into, so the message and its follow-ups share one session.
	ProspectiveThread string
}

// Media describes one inbound attachment reference and what the connector knows about it.
type Media struct {
	// Fetchable reference: a public chat app URL or a connector re-host under /relay/media/.
	URL string
	// Attachment kind ("image", "audio", "voice", "video" or "document"), MIME type, size, original filename and caption.
	Kind, MIME, Filename, Caption string
	Size                          int64
}

// Quote is what an inbound reply quoted, as far as the connector had it in hand.
type Quote struct {
	Text, Author string
	// Own reports that the quoted message was written by the fronted bot.
	Own bool
}

// Answer is a press on an interactive prompt the link sent, crossing back as an inbound event.
type Answer struct {
	// Prompt ID the link minted and the option the user picked, with its label and the prompt message ID when known.
	Prompt, Option, Label, Message string
}

// Remark is one read-only message from the surrounding channel the connector attached for context.
type Remark struct {
	Text, Author, AuthorID string
}

// Event is one inbound message the connector delivered.
type Event struct {
	Text string
	// Message type the connector classified ("text", "command", "image", ...).
	Type   string
	Source Source
	// Platform message ID and the ID of the message it replies to.
	MessageID, ReplyToID string
	Quote                *Quote
	Media                []Media
	// Surrounding channel messages, oldest first, and whether the connector failed to collect them.
	Context      []Remark
	ContextError bool
	// Prompt answer carried by a button press, or nil.
	Answer *Answer
}

// readEvent rebuilds an inbound event from the connector's normalized payload.
func readEvent(o object) Event {
	src := o.object("source")
	source := Source{Platform: src.text("platform"), ChatID: src.text("chat_id"), ChatType: src.text("chat_type"),
		ChatName: src.text("chat_name"), ChatTopic: src.text("chat_topic"), UserID: src.text("user_id"), Handle: src.text("user_handle"),
		ThreadID: src.text("thread_id"), ParentChatID: src.text("parent_chat_id"), UserIDAlt: src.text("user_id_alt"),
		ChatIDAlt: src.text("chat_id_alt"), ScopeID: src.text("scope_id"), MessageID: src.text("message_id"), Profile: src.text("profile"),
		AutoThread: src.flag("auto_thread_created"), AutoThreadName: src.text("auto_thread_initial_name"),
		ProspectiveThread: src.text("prospective_thread_id")}
	// Native adapters show the display name; session keys use the user ID, so this only affects presentation.
	source.UserName = firstOf(src.text("user_display_name"), src.text("user_name"), source.Handle)
	if source.ChatType == "" {
		source.ChatType = "dm"
	}
	event := Event{Text: o.text("text"), Type: firstOf(o.text("message_type"), "text"), Source: source, MessageID: o.text("message_id"),
		ReplyToID: o.text("reply_to_message_id"), Media: readMedia(o), Context: readContext(o.list("context")),
		ContextError: o.flag("context_error")}
	if quoted := o.object("reply_to"); quoted != nil {
		event.Quote = &Quote{Text: quoted.text("text"), Author: quoted.text("author"), Own: quoted.flag("is_own")}
	}
	if pressed := o.object("prompt_response"); pressed != nil {
		event.Answer = &Answer{Prompt: pressed.text("prompt_id"), Option: pressed.text("option_id"), Label: pressed.text("label"),
			Message: pressed.text("prompt_message_id")}
	}
	return event
}

// readMedia pairs each media_urls entry with the media[] record that names the same URL. The two lists are independent on the wire
// and may disagree in order, so records are matched by URL, never by position.
func readMedia(o object) []Media {
	records := map[string]object{}
	for _, raw := range o.list("media") {
		if record := parse(raw); record != nil {
			if address := record.text("url"); address != "" {
				records[address] = record
			}
		}
	}
	var out []Media
	for _, address := range o.strings("media_urls") {
		media := Media{URL: address}
		if record, ok := records[address]; ok {
			media.Kind, media.MIME, media.Filename, media.Caption = record.text("kind"), record.text("mime"), record.text("filename"),
				record.text("caption")
			if size, ok := record.number("size"); ok && size > 0 {
				media.Size = int64(size)
			}
		}
		out = append(out, media)
	}
	return out
}

// readContext keeps the context entries that carry text.
func readContext(list []json.RawMessage) []Remark {
	var out []Remark
	for _, raw := range list {
		item := parse(raw)
		if text := item.text("text"); text != "" {
			src := item.object("source")
			out = append(out, Remark{Text: text, Author: firstOf(src.text("user_name"), src.text("user_id")), AuthorID: src.text("user_id")})
		}
	}
	return out
}

// Forward is a passthrough request the connector already acknowledged at its edge (a Discord interaction, for example) and then
// forwarded down the link. The connector verified its signature and removed any shared credential, so the link verifies nothing.
type Forward struct {
	Platform, Bot, Method, Path string
	// Request headers in arrival order.
	Headers [][2]string
	// Exact request body bytes.
	Body []byte
	// Agent profile the connector routed the request to, or empty.
	Profile string
}

// readForward rebuilds a passthrough forward, decoding its base64 body.
func readForward(o object) Forward {
	body, err := base64.StdEncoding.DecodeString(o.text("bodyB64"))
	if err != nil {
		body = nil
	}
	forward := Forward{Platform: o.text("platform"), Bot: o.text("botId"), Method: o.text("method"), Path: o.text("path"), Body: body,
		Profile: o.text("profile")}
	for _, raw := range o.list("headers") {
		var pair []json.RawMessage
		if json.Unmarshal(raw, &pair) != nil || len(pair) != 2 {
			continue
		}
		var name, value string
		if json.Unmarshal(pair[0], &name) == nil && json.Unmarshal(pair[1], &value) == nil {
			forward.Headers = append(forward.Headers, [2]string{name, value})
		}
	}
	return forward
}

// Option is one choice on an interactive prompt.
type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Style hint: "primary", "success", "danger" or "secondary".
	Style string `json:"style,omitempty"`
}

// Chunk is one task on a task card.
type Chunk struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// "in_progress", "complete" or "error".
	Status string `json:"status"`
}

// Hints asks the connector to render a reply with block-level formatting.
type Hints struct {
	Rich     bool `json:"rich_blocks,omitempty"`
	Markdown bool `json:"markdown_blocks,omitempty"`
}

// Metadata travels on every chat-addressed frame: the tenant discriminators captured inbound, so the connector can resolve the
// owning tenant, plus placement and rendering hints.
type Metadata struct {
	ScopeID string `json:"scope_id,omitempty"`
	UserID  string `json:"user_id,omitempty"`
	// Agent profile the connector routed the chat's inbound to, echoed so its next forward for the chat reaches the same agent.
	Profile string `json:"profile,omitempty"`
	// Thread the frame posts into; the Slack sender threads on these only.
	ThreadID string `json:"thread_id,omitempty"`
	ThreadTS string `json:"thread_ts,omitempty"`
	// Message the reply answers, mirrored for senders that thread on it.
	ReplyTo string `json:"reply_to_message_id,omitempty"`
	Hints   *Hints `json:"format_hints,omitempty"`
	// Slack link and media preview choices, sent only when configured.
	UnfurlLinks *bool `json:"unfurl_links,omitempty"`
	UnfurlMedia *bool `json:"unfurl_media,omitempty"`
}

// Action is one outbound op. Fields an op does not use stay empty and are left off the wire.
type Action struct {
	Op     string `json:"op"`
	ChatID string `json:"chat_id,omitempty"`
	// Message to edit, delete or react to, the thread to rename, or the anchor of a new thread.
	MessageID string `json:"message_id,omitempty"`
	// Text, caption or question. Nil leaves the field off: a typing frame without content shows the default indicator, while an empty
	// string asks Slack to clear its status line.
	Content *string `json:"content,omitempty"`
	ReplyTo string  `json:"reply_to,omitempty"`
	// Capability follow-up: the session the capability is bound to and its kind (for example "discord.interaction_token").
	SessionKey string `json:"session_key,omitempty"`
	Kind       string `json:"kind,omitempty"`
	// Media by reference.
	MediaKind string `json:"media_kind,omitempty"`
	Source    string `json:"source_url,omitempty"`
	Filename  string `json:"filename,omitempty"`
	// Interactive prompt.
	PromptKind string   `json:"prompt_kind,omitempty"`
	PromptID   string   `json:"prompt_id,omitempty"`
	Options    []Option `json:"options,omitempty"`
	Timeout    int      `json:"timeout_s,omitempty"`
	// Reaction.
	Emoji  string `json:"emoji,omitempty"`
	Remove bool   `json:"remove,omitempty"`
	// Thread lifecycle. The guards keep a human rename from being overwritten.
	ThreadName       string  `json:"thread_name,omitempty"`
	OnlyIfName       *string `json:"only_if_current_name,omitempty"`
	OnlyIfConnectors bool    `json:"only_if_connector_created,omitempty"`
	// Native draft stream; Final seals it.
	Draft *int64 `json:"draft_id,omitempty"`
	Final *bool  `json:"final,omitempty"`
	// Task card.
	Card   string  `json:"card_id,omitempty"`
	Chunks []Chunk `json:"chunks,omitempty"`
	// Metadata is present on every chat-addressed op.
	Metadata *Metadata `json:"metadata,omitempty"`
}

// Text returns a pointer to s for Action.Content.
func Text(s string) *string {
	return &s
}

// Result is the connector's answer to one outbound op.
type Result struct {
	Success bool
	// Posted message ID, and the thread a post created or was routed into with the name the connector gave it.
	MessageID, ThreadID, ThreadName string
	Error, Code                     string
	// Ambiguous marks a frame that reached the wire without an answer: the connector may have applied it.
	Ambiguous bool
	// Chat details answered to get_chat_info.
	ChatName, ChatType string
}

// readResult rebuilds an outbound result.
func readResult(o object) Result {
	result := Result{Success: o.flag("success"), MessageID: o.text("message_id"), ThreadID: o.text("thread_id"),
		ThreadName: o.text("auto_thread_name"), Error: o.text("error"), Code: o.text("code"), Ambiguous: o.flag("ambiguous")}
	info := o.object("chat_info")
	if info == nil {
		info = o
	}
	result.ChatName, result.ChatType = info.text("name"), info.text("type")
	return result
}

// failure returns a definite failed result, one whose frame never reached the wire.
func failure(text string) Result {
	return Result{Error: text}
}

// unconfirmed returns a failed result whose frame reached the wire but whose answer never came.
func unconfirmed(text string) Result {
	return Result{Error: text, Ambiguous: true}
}

// firstOf returns the first non-blank value.
func firstOf(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
