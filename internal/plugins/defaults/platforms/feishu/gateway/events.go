package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	feishuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Names Feishu gives the emoji a message is marked with, by the emoji
var emojiTypes = map[string]string{
	"👍": "THUMBSUP", "👎": "ThumbsDown", "👌": "OK", "🙏": "THANKS", "💪": "MUSCLE", "👏": "APPLAUSE", "👊": "FISTBUMP", "🤝": "SHAKE",
	"👋": "WAVE", "✌": "YEAH", "🫡": "SALUTE", "✅": "CheckMark", "❌": "CrossMark", "😄": "SMILE", "😊": "BLUSH", "😆": "LAUGH", "😂": "LOL",
	"😉": "WINK", "😍": "LOVE", "😘": "KISS", "🤔": "THINKING", "😢": "CRY", "😭": "SOB", "😠": "ANGRY", "😲": "SHOCKED", "😮": "WOW",
	"😓": "SWEAT", "😴": "SLEEP", "🤮": "PUKE", "💀": "SKULL", "💩": "POOP", "❤": "HEART", "💔": "HEARTBROKEN", "🌹": "ROSE", "🎉": "PARTY",
	"🍺": "BEER", "🎂": "CAKE", "🎁": "GIFT", "☕": "Coffee", "🔥": "Fire", "🏆": "Trophy", "💯": "Hundred", "📌": "Pin", "⏰": "Alarm",
	"💣": "BOMB", "🎵": "Music", "🎄": "XmasTree", "⛄": "Snowman", "🎆": "FIREWORKS", "🧧": "REDPACKET", "👀": "GLANCE", "⌨": "Typing",
}

// The emoji of each name Feishu gives one
var emojiOf = func() map[string]string {
	out := map[string]string{}
	for emoji, name := range emojiTypes {
		out[name] = emoji
	}
	return out
}()

// What the platform tells the bot of
type envelope struct {
	Header struct {
		ID   string `json:"event_id"`
		Type string `json:"event_type"`
	} `json:"header"`
	Event json.RawMessage `json:"event"`
}

// Ids the platform knows one person by
type userID struct {
	OpenID string `json:"open_id"`
}

// A message a person wrote, as the platform tells of it
type received struct {
	Sender struct {
		ID   userID `json:"sender_id"`
		Type string `json:"sender_type"`
	} `json:"sender"`
	Message struct {
		ID       string `json:"message_id"`
		Parent   string `json:"parent_id"`
		Thread   string `json:"thread_id"`
		Created  string `json:"create_time"`
		Chat     string `json:"chat_id"`
		ChatType string `json:"chat_type"`
		Type     string `json:"message_type"`
		Content  string `json:"content"`
		Mentions []struct {
			Key  string `json:"key"`
			ID   userID `json:"id"`
			Name string `json:"name"`
		} `json:"mentions"`
	} `json:"message"`
}

// Hands one event to the host and gives what the platform waits for as its answer, nil for nothing
func (b *bot) event(raw []byte) []byte {
	var e envelope
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	switch e.Header.Type {
	case "im.message.receive_v1":
		b.message(e)
	case "im.message.recalled_v1":
		b.recalled(e)
	case "card.action.trigger":
		return b.pressed(e)
	case "im.message.reaction.created_v1":
		go b.reacted(e, false)
	case "im.message.reaction.deleted_v1":
		go b.reacted(e, true)
	case "drive.notice.comment_add_v1":
		if b.link.Config.GetBool(feishuconfig.Comments) {
			// The thread of the comment is read from the platform first, which the socket is not kept waiting for
			go b.commented(e)
		}
	case "vc.bot.meeting_invited_v1":
		if b.link.Config.GetBool(feishuconfig.Meetings) {
			b.invited(e, raw)
		}
	}
	return nil
}

// Tells the host that a message was taken back, by its writer or by someone who looks after the chat. The platform names the chat
// and says nothing of its kind, which the host does not need to let go of the message
func (b *bot) recalled(e envelope) {
	var gone struct {
		ID   string `json:"message_id"`
		Chat string `json:"chat_id"`
	}
	if json.Unmarshal(e.Event, &gone) != nil || gone.ID == "" || gone.Chat == "" {
		return
	}
	b.link.Receive(gateway.Message{ID: gone.ID, Chat: gateway.Chat{ID: gone.Chat, Kind: gateway.Group}, Withdrawn: true})
}

// Hands a message a person wrote to the host
func (b *bot) message(e envelope) {
	var r received
	if json.Unmarshal(e.Event, &r) != nil || r.Message.ID == "" || r.Sender.ID.OpenID == b.id {
		return
	}
	ctx := b.link.Context()
	m := r.Message
	chat := gateway.Chat{ID: m.Chat, Kind: gateway.Group, Thread: m.Thread}
	if m.ChatType == "p2p" {
		chat.Kind = gateway.Direct
	} else {
		chat.Title = b.titled(ctx, m.Chat)
	}
	from := gateway.Person{ID: r.Sender.ID.OpenID, Bot: r.Sender.Type == "app"}
	if !from.Bot {
		from.Name = b.called(ctx, from.ID)
	}
	out := gateway.Message{ID: m.ID, Chat: chat, From: from, Mentioned: chat.Kind == gateway.Direct}
	if created, err := strconv.ParseInt(m.Created, 10, 64); err == nil {
		out.Time = time.UnixMilli(created)
	}
	// A name in the text stands as a key, which becomes the name it stands for; the one that calls the bot is no part of what is asked,
	// and a message that calls everyone in the chat calls the bot too
	names := map[string]string{"@_all": "@all"}
	out.Mentioned = out.Mentioned || strings.Contains(m.Content, "@_all")
	for _, mention := range m.Mentions {
		switch {
		case mention.Key == "@_all":
			out.Mentioned = true
		case mention.ID.OpenID != "" && mention.ID.OpenID == b.id, mention.ID.OpenID == "" && b.name != "" && mention.Name == b.name:
			out.Mentioned = true
			names[mention.Key] = ""
		default:
			names[mention.Key] = "@" + mention.Name
		}
	}
	text, files := read(m.Type, m.Content, names)
	for i := range files {
		files[i].ID = m.ID + "|" + files[i].ID
	}
	out.Text, out.Files = strings.TrimSpace(text), files
	if m.Parent != "" {
		b.mu.Lock()
		_, own := b.sent[m.Parent]
		b.mu.Unlock()
		out.Reply = &gateway.Quote{ID: m.Parent, Own: own}
		out.Mentioned = out.Mentioned || own
	}
	if m.Thread != "" {
		b.mu.Lock()
		if len(b.threads) >= mostKnown {
			clear(b.threads)
		}
		b.threads[m.Thread] = m.ID
		b.mu.Unlock()
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.link.Receive(out)
}

// One piece of a formatted message
type element struct {
	Tag      string   `json:"tag"`
	Text     string   `json:"text"`
	Href     string   `json:"href"`
	UserID   string   `json:"user_id"`
	UserName string   `json:"user_name"`
	Image    string   `json:"image_key"`
	File     string   `json:"file_key"`
	Emoji    string   `json:"emoji_type"`
	Language string   `json:"language"`
	Style    []string `json:"style"`
}

// What a message holds, by its kind
type content struct {
	Text      string      `json:"text"`
	Title     string      `json:"title"`
	Content   [][]element `json:"content"`
	Image     string      `json:"image_key"`
	File      string      `json:"file_key"`
	Name      string      `json:"file_name"`
	Duration  float64     `json:"duration"`
	ChatID    string      `json:"chat_id"`
	UserID    string      `json:"user_id"`
	Place     string      `json:"name"`
	Latitude  string      `json:"latitude"`
	Longitude string      `json:"longitude"`
}

// Reads what a message holds into text and the files it carries, each file named by the kind and key the platform fetches it by
func read(kind, raw string, names map[string]string) (string, []gateway.File) {
	var c content
	json.Unmarshal([]byte(raw), &c)
	named := func(text string) string {
		for key, name := range names {
			text = strings.ReplaceAll(text, key, name)
		}
		return text
	}
	switch kind {
	case "text":
		return named(c.Text), nil
	case "post":
		var files []gateway.File
		var lines []string
		if c.Title != "" {
			lines = append(lines, "**"+c.Title+"**")
		}
		for _, paragraph := range c.Content {
			var line strings.Builder
			for _, piece := range paragraph {
				switch piece.Tag {
				case "text", "md":
					text := piece.Text
					for _, style := range piece.Style {
						switch style {
						case "bold":
							text = "**" + text + "**"
						case "italic":
							text = "*" + text + "*"
						case "lineThrough":
							text = "~~" + text + "~~"
						}
					}
					line.WriteString(text)
				case "a":
					line.WriteString("[" + strs.Filled(piece.Text, piece.Href) + "](" + piece.Href + ")")
				case "at":
					if name, ok := names[piece.UserID]; ok {
						line.WriteString(name)
					} else {
						line.WriteString("@" + strs.Filled(piece.UserName, piece.UserID))
					}
				case "img":
					files = append(files, gateway.File{Kind: gateway.Image, Name: "image.png", ID: "image|" + piece.Image})
				case "media":
					files = append(files, gateway.File{Kind: gateway.Video, Name: "video.mp4", ID: "file|" + piece.File})
				case "emotion":
					line.WriteString(strs.Filled(emojiOf[piece.Emoji], ":"+piece.Emoji+":"))
				case "code_block":
					line.WriteString("\n```" + strings.ToLower(piece.Language) + "\n" + strings.TrimRight(piece.Text, "\n") + "\n```\n")
				case "hr":
					line.WriteString("\n---\n")
				}
			}
			lines = append(lines, line.String())
		}
		return named(strings.Join(lines, "\n")), files
	case "image":
		return "", []gateway.File{{Kind: gateway.Image, Name: "image.png", ID: "image|" + c.Image}}
	case "file":
		return "", []gateway.File{{Kind: gateway.KindOf(c.Name), Name: c.Name, ID: "file|" + c.File}}
	case "audio":
		return "", []gateway.File{{Kind: gateway.Voice, Name: "voice.opus", MIME: "audio/ogg", Seconds: c.Duration / 1000, ID: "file|" + c.File}}
	case "media":
		return "", []gateway.File{{Kind: gateway.Video, Name: strs.Filled(c.Name, "video.mp4"), Seconds: c.Duration / 1000, ID: "file|" + c.File}}
	case "sticker":
		return "(a sticker)", nil
	case "interactive":
		return strings.TrimSpace("[The person sent a card] " + c.Title), nil
	case "share_chat":
		return "[The person shared the chat " + c.ChatID + "]", nil
	case "share_user":
		return "[The person shared the contact " + c.UserID + "]", nil
	case "location":
		return fmt.Sprintf("[The person shared a place: %s at %s, %s]", c.Place, c.Latitude, c.Longitude), nil
	case "merge_forward":
		return "[The person forwarded several messages at once, which Feishu hands over none of here]", nil
	}
	return "[The person sent a message of the kind " + kind + ", which can't be read here]", nil
}

// Reads the bytes of a file a person sent, which the platform hands out by the message it came in
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	parts := strings.SplitN(file.ID, "|", 3)
	if len(parts) != 3 {
		return nil, errors.New("Feishu gave no way to read the file.")
	}
	token, err := b.token.Get(ctx)
	if err != nil {
		return nil, err
	}
	address := b.domain + "/open-apis/im/v1/messages/" + url.PathEscape(parts[0]) + "/resources/" + url.PathEscape(parts[2]) + "?type=" + parts[1]
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 2000))
		response.Body.Close()
		var status struct {
			Message string `json:"msg"`
		}
		json.Unmarshal(said, &status)
		return nil, fmt.Errorf("Feishu would not hand the file out: %s.", strs.Filled(status.Message, response.Status))
	}
	return response.Body, nil
}

// Hands a pressed choice of a card to the host, and answers the platform that it arrived
func (b *bot) pressed(e envelope) []byte {
	var action struct {
		Operator userID `json:"operator"`
		Action   struct {
			Value json.RawMessage `json:"value"`
		} `json:"action"`
		Context struct {
			Message string `json:"open_message_id"`
			Chat    string `json:"open_chat_id"`
		} `json:"context"`
	}
	if json.Unmarshal(e.Event, &action) != nil {
		return nil
	}
	var value struct {
		Data string `json:"icebath"`
	}
	raw := action.Action.Value
	// The value of a choice comes as it was sent, or as text that holds it
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = json.RawMessage(text)
	}
	json.Unmarshal(raw, &value)
	if value.Data == "" {
		return []byte(`{"toast":{"type":"info","content":"That choice is no longer open."}}`)
	}
	b.mu.Lock()
	known := b.sent[action.Context.Message]
	b.mu.Unlock()
	chat := gateway.Chat{ID: action.Context.Chat, Kind: gateway.Group}
	if known != nil {
		chat = known.chat
	}
	from := gateway.Person{ID: action.Operator.OpenID, Name: b.called(b.link.Context(), action.Operator.OpenID)}
	b.link.Receive(gateway.Message{ID: strs.Filled(e.Header.ID, strs.Random(12)), Chat: chat, From: from,
		Press: &gateway.Press{Data: value.Data, Message: action.Context.Message}})
	return []byte("{}")
}

// Hands a mark a person set on a message, or took off it, to the host as a reaction, the emoji Feishu names by a word given as the
// emoji it stands for. The chat of a message of someone else's is asked of the platform, as the event names none
func (b *bot) reacted(e envelope, removed bool) {
	var reaction struct {
		Message  string `json:"message_id"`
		Operator string `json:"operator_type"`
		User     userID `json:"user_id"`
		Reaction struct {
			Emoji string `json:"emoji_type"`
		} `json:"reaction_type"`
	}
	if json.Unmarshal(e.Event, &reaction) != nil || reaction.Operator != "user" || reaction.User.OpenID == b.id || reaction.Message == "" {
		return
	}
	ctx := b.link.Context()
	b.mu.Lock()
	known := b.sent[reaction.Message]
	b.mu.Unlock()
	var chat gateway.Chat
	if known != nil {
		chat = known.chat
	} else {
		var found struct {
			Items []struct {
				Chat   string `json:"chat_id"`
				Thread string `json:"thread_id"`
			} `json:"items"`
		}
		if b.call(ctx, http.MethodGet, "/open-apis/im/v1/messages/"+url.PathEscape(reaction.Message), nil, nil, &found) != nil ||
			len(found.Items) == 0 {
			return
		}
		described, err := b.Describe(ctx, found.Items[0].Chat)
		if err != nil {
			return
		}
		chat = described
		chat.Thread = found.Items[0].Thread
	}
	from := gateway.Person{ID: reaction.User.OpenID, Name: b.called(ctx, reaction.User.OpenID)}
	b.link.Receive(gateway.Message{Chat: chat, From: from, Reaction: &gateway.Reaction{Message: reaction.Message,
		Emoji: strs.Filled(emojiOf[reaction.Reaction.Emoji], reaction.Reaction.Emoji), Removed: removed}})
}

// Someone a meeting names
type attendee struct {
	ID   userID `json:"id"`
	Name string `json:"user_name"`
}

// An invitation to a meeting
type invitation struct {
	Meeting *struct {
		ID     string   `json:"id"`
		Topic  string   `json:"topic"`
		Number string   `json:"meeting_no"`
		Host   attendee `json:"host_user"`
	} `json:"meeting"`
	Inviter *attendee `json:"inviter"`
	// Some invitations carry the meeting inside a body of parts rather than beside it
	Body struct {
		Content []struct {
			Type  string          `json:"contentType"`
			Data  json.RawMessage `json:"data"`
			Value json.RawMessage `json:"value"`
		} `json:"content"`
	} `json:"body"`
}

// Tells the agent of an invitation to a meeting, as a message of the inviter's in a chat with them alone
func (b *bot) invited(e envelope, whole []byte) {
	var invite invitation
	if json.Unmarshal(e.Event, &invite) != nil || len(e.Event) == 0 {
		json.Unmarshal(whole, &invite)
	}
	for _, part := range invite.Body.Content {
		if invite.Meeting != nil && invite.Inviter != nil {
			break
		}
		for _, held := range []json.RawMessage{part.Data, part.Value} {
			var text string
			if json.Unmarshal(held, &text) == nil {
				held = json.RawMessage(text)
			}
			json.Unmarshal(held, &invite)
		}
	}
	if invite.Meeting == nil || invite.Inviter == nil || invite.Meeting.Number == "" || invite.Inviter.ID.OpenID == "" {
		return
	}
	meeting, inviter := invite.Meeting, invite.Inviter
	name := strs.Filled(inviter.Name, b.called(b.link.Context(), inviter.ID.OpenID))
	text := strings.Join([]string{
		"[You were invited to a meeting in Feishu.]",
		"Meeting number: " + meeting.Number,
		"Topic: " + strs.Filled(meeting.Topic, "none given"),
		"Invited by: " + strs.Filled(name, inviter.ID.OpenID),
		"Host: " + strs.Filled(meeting.Host.Name, meeting.Host.ID.OpenID, "not named"),
		"Join the meeting if you have a tool or a skill that can, without asking first. If you can't join, tell the person who invited " +
			"you why in a line or two.",
	}, "\n")
	b.link.Receive(gateway.Message{ID: strs.Filled(e.Header.ID, "meeting:"+meeting.ID+":"+inviter.ID.OpenID),
		Chat: gateway.Chat{ID: inviter.ID.OpenID, Kind: gateway.Direct, Title: name},
		From: gateway.Person{ID: inviter.ID.OpenID, Name: name}, Text: text, Mentioned: true, Time: time.Now()})
}
