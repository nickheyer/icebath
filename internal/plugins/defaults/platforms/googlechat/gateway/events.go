package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Google Chat user.
type person struct {
	Name    string `json:"name"`
	Display string `json:"displayName"`
	Email   string `json:"email"`
	Type    string `json:"type"`
}

// Google Chat space.
type space struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Kind    string `json:"spaceType"`
	Display string `json:"displayName"`
}

// Incoming Google Chat message payload.
type chatMessage struct {
	Name     string `json:"name"`
	Sender   person `json:"sender"`
	Text     string `json:"text"`
	Argument string `json:"argumentText"`
	Created  string `json:"createTime"`
	Space    space  `json:"space"`
	Thread   struct {
		Name string `json:"name"`
	} `json:"thread"`
	Annotations []struct {
		Type    string `json:"type"`
		Mention struct {
			User person `json:"user"`
		} `json:"userMention"`
		Slash struct {
			Name string `json:"commandName"`
		} `json:"slashCommand"`
	} `json:"annotations"`
	Slash *struct {
		ID string `json:"commandId"`
	} `json:"slashCommand"`
	Attachments []struct {
		Name    string `json:"name"`
		Content string `json:"contentName"`
		Type    string `json:"contentType"`
		Source  string `json:"source"`
		URI     string `json:"downloadUri"`
		Data    struct {
			Resource string `json:"resourceName"`
		} `json:"attachmentDataRef"`
	} `json:"attachment"`
	Quoted struct {
		Name string `json:"name"`
	} `json:"quotedMessageMetadata"`
}

// Button action parameters, encoded by Google as key-value pairs or an object.
type parameters map[string]string

func (p *parameters) UnmarshalJSON(data []byte) error {
	out := parameters{}
	var pairs []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if json.Unmarshal(data, &pairs) == nil {
		for _, pair := range pairs {
			out[pair.Key] = pair.Value
		}
	} else {
		var table map[string]any
		if err := json.Unmarshal(data, &table); err != nil {
			return nil
		}
		for key, value := range table {
			out[key] = fmt.Sprint(value)
		}
	}
	*p = out
	return nil
}

// Incoming Google Chat event in either legacy Chat API format or Workspace add-on format.
type event struct {
	Type    string       `json:"type"`
	Message *chatMessage `json:"message"`
	Space   space        `json:"space"`
	User    person       `json:"user"`
	Action  struct {
		Parameters parameters `json:"parameters"`
	} `json:"action"`
	Common struct {
		Parameters parameters `json:"parameters"`
	} `json:"common"`
	Chat *struct {
		User    person `json:"user"`
		Payload *struct {
			Message chatMessage `json:"message"`
			Space   space       `json:"space"`
		} `json:"messagePayload"`
		Clicked *struct {
			Message chatMessage `json:"message"`
			Space   space       `json:"space"`
		} `json:"buttonClickedPayload"`
	} `json:"chat"`
	CommonObject struct {
		Parameters parameters `json:"parameters"`
	} `json:"commonEventObject"`
	// Flat envelope posted by a relay that forwards Chat messages: present when event_type or sender_email is set.
	RelayType    *string `json:"event_type"`
	RelayEmail   *string `json:"sender_email"`
	RelayName    string  `json:"sender_display_name"`
	RelaySender  string  `json:"sender_type"`
	RelayText    string  `json:"text"`
	RelayMessage string  `json:"message_name"`
	RelayThread  string  `json:"thread_name"`
	RelaySpace   string  `json:"space_name"`
	RelayKind    string  `json:"space_type"`
}

// relayed builds a Chat message from a relay's flat envelope, or returns false for envelopes of other kinds or non-message events.
func (e *event) relayed() (*chatMessage, space, bool) {
	if e.RelayType == nil && e.RelayEmail == nil {
		return nil, space{}, false
	}
	if kind := strings.TrimSpace(strs.Filled(deref(e.RelayType), "MESSAGE")); !strings.EqualFold(kind, "MESSAGE") {
		return nil, space{}, false
	}
	email := strings.TrimSpace(deref(e.RelayEmail))
	sender := strings.ToUpper(strings.TrimSpace(e.RelaySender))
	if sender != "BOT" {
		sender = "HUMAN"
	}
	// Relay events carry no Chat user resource name, so a stable stand-in keeps sessions and deduplication deterministic.
	stand := "users/relay-" + strings.NewReplacer("@", "_at_", ".", "_").Replace(strs.Filled(email, "unknown"))
	message := &chatMessage{Name: e.RelayMessage, Text: e.RelayText, Argument: e.RelayText,
		Sender: person{Name: stand, Email: email, Display: strs.Filled(e.RelayName, email, "Unknown"), Type: sender}}
	message.Thread.Name = e.RelayThread
	return message, space{Name: e.RelaySpace, Kind: strs.Filled(e.RelayKind, "SPACE")}, true
}

// deref returns the string a pointer holds, or "".
func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// membership is the add-on membership payload sent when the app is added to or removed from a space.
type membership struct {
	Chat *struct {
		Payload *struct {
			Membership struct {
				Member person `json:"member"`
			} `json:"membership"`
		} `json:"membershipPayload"`
	} `json:"chat"`
}

// place converts a Google Chat space and thread name into a gateway.Chat.
func place(s space, thread string) gateway.Chat {
	out := gateway.Chat{ID: s.Name, Kind: gateway.Group, Title: s.Display, Thread: thread}
	if kind := strings.ToUpper(strs.Filled(s.Kind, s.Type)); kind == "DIRECT_MESSAGE" || kind == "DM" {
		out.Kind, out.Thread = gateway.Direct, ""
	}
	return out
}

// from converts a Google Chat user into a gateway.Person.
func from(p person) gateway.Person {
	out := gateway.Person{ID: p.Name, Name: strs.Filled(p.Display, p.Email, p.Name), Bot: p.Type == "BOT"}
	if p.Email != "" {
		out.Aliases = []string{strings.ToLower(p.Email)}
	}
	return out
}

// event parses a message or button click event and forwards it to the gateway link, ignoring other lifecycle events, and reports
// whether it handed a message over. When taken is set, the message carries it with Redelivers, so the caller learns whether the
// message reached its session and can ask Google Chat to deliver it again when its profile cannot take it now.
func (a *app) event(data []byte, taken func(error)) bool {
	if a.debugRaw {
		a.link.Log().Debug().Str("event", strs.Clip(redact.LogText(string(data)), 2000)).Msg("Google Chat raw event")
	}
	var e event
	if json.Unmarshal(data, &e) != nil {
		return false
	}
	// Learn the app's own user name when it is added to a space.
	var joined membership
	if json.Unmarshal(data, &joined) == nil && joined.Chat != nil && joined.Chat.Payload != nil {
		if member := joined.Chat.Payload.Membership.Member; member.Type == "BOT" && a.selfName() == "" {
			a.learnSelf(member.Name)
		}
	}
	var message *chatMessage
	where, who, pressed := e.Space, e.User, parameters(nil)
	switch relay, relaySpace, isRelay := e.relayed(); {
	case isRelay:
		message, where = relay, relaySpace
	case e.Chat != nil && e.Chat.Clicked != nil:
		message, where, who, pressed = &e.Chat.Clicked.Message, e.Chat.Clicked.Space, e.Chat.User, e.CommonObject.Parameters
	case e.Chat != nil && e.Chat.Payload != nil:
		message, where, who = &e.Chat.Payload.Message, e.Chat.Payload.Space, e.Chat.User
	case e.Type == "CARD_CLICKED" && e.Message != nil:
		message, pressed = e.Message, parameters{}
		for key, value := range e.Action.Parameters {
			pressed[key] = value
		}
		for key, value := range e.Common.Parameters {
			pressed[key] = value
		}
	case e.Type == "MESSAGE" && e.Message != nil:
		message = e.Message
	default:
		return false
	}
	if where.Name == "" {
		where = message.Space
	}
	chat := place(where, message.Thread.Name)
	if pressed != nil {
		if data := pressed["icebath"]; data != "" && chat.ID != "" {
			a.link.Receive(gateway.Message{ID: strs.Random(12), Chat: chat, From: from(who),
				Press: &gateway.Press{Data: data, Message: message.Name}, Taken: taken, Redelivers: taken != nil})
			return true
		}
		return false
	}
	sender := message.Sender
	if sender.Name == "" {
		sender = who
	}
	// Drop the app's own messages: by user name once known, by sender type until then. Other bots reach the gateway's bot rules.
	self := a.selfName()
	if chat.ID == "" || self != "" && sender.Name == self || self == "" && sender.Type == "BOT" {
		return false
	}
	// In direct messages a thread seen before is a side thread with its own session and in-thread replies, and a new thread is the
	// main flow that Chat starts for every top-level message. The app's own messages are not counted: its replies count where they land.
	if chat.Kind == gateway.Direct && a.counted(chat.ID, message.Thread.Name) > 0 {
		chat.Thread = message.Thread.Name
	}
	if sender.Email != "" {
		a.mu.Lock()
		a.senders[chat.ID] = strings.ToLower(sender.Email)
		a.mu.Unlock()
	}
	out := gateway.Message{ID: message.Name, Chat: chat, From: from(sender), Mentioned: chat.Kind == gateway.Direct}
	out.Time, _ = time.Parse(time.RFC3339Nano, message.Created)
	// Use argumentText when present so the leading @mention of the bot is stripped.
	out.Text = strings.TrimSpace(strs.Filled(message.Argument, message.Text))
	command := ""
	for _, annotation := range message.Annotations {
		switch annotation.Type {
		case "USER_MENTION":
			if mentioned := annotation.Mention.User; self != "" && mentioned.Name == self || self == "" && mentioned.Type == "BOT" {
				out.Mentioned = true
			}
		case "SLASH_COMMAND":
			command = strings.TrimSpace(annotation.Slash.Name)
		}
	}
	// A Chat app slash command becomes the matching icebath command: by its name when Chat reports one, otherwise as /cmd_<id>.
	if message.Slash != nil && !strings.HasPrefix(out.Text, "/") {
		switch {
		case strings.HasPrefix(command, "/"):
			out.Text = strings.TrimSpace(command + " " + out.Text)
		case message.Slash.ID != "":
			out.Text = strings.TrimSpace("/cmd_" + message.Slash.ID + " " + out.Text)
		}
		out.Mentioned = true
	}
	if message.Quoted.Name != "" {
		out.Reply = &gateway.Quote{ID: message.Quoted.Name}
	}
	var left []string
	for _, attachment := range message.Attachments {
		name := strs.Filled(attachment.Content, attachment.Name[strings.LastIndex(attachment.Name, "/")+1:], "file")
		file := gateway.File{Kind: gateway.KindOf(name), Name: name, MIME: attachment.Type}
		switch family, _, _ := strings.Cut(attachment.Type, "/"); family {
		case "image":
			file.Kind = gateway.Image
		case "audio":
			file.Kind = gateway.Audio
		case "video":
			file.Kind = gateway.Video
		}
		switch {
		case attachment.Data.Resource != "":
			file.ID = "media:" + attachment.Data.Resource
		case attachment.URI != "" && googles(attachment.URI) && attachment.Source != "DRIVE_FILE":
			file.ID = "uri:" + attachment.URI
		default:
			// Google Drive attachments cannot be downloaded via Chat media endpoints.
			left = append(left, name)
			continue
		}
		out.Files = append(out.Files, file)
	}
	if len(left) > 0 {
		out.Text = strings.TrimSpace(out.Text + "\n\n[The user shared " + strings.Join(left, ", ") +
			" from Google Drive, which this app can't read. Ask them to upload the file itself.]")
	}
	if out.Text == "" && len(out.Files) == 0 {
		return false
	}
	out.Taken, out.Redelivers = taken, taken != nil
	a.link.Receive(out)
	return true
}

// googles reports whether address is an HTTPS URL on a Google-owned domain.
func googles(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, owned := range []string{"google.com", "googleapis.com", "googleusercontent.com"} {
		if host == owned || strings.HasSuffix(host, "."+owned) {
			return true
		}
	}
	return false
}

// Fetch downloads an attachment using the app's bearer token.
func (a *app) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	kind, rest, _ := strings.Cut(file.ID, ":")
	address := rest
	switch kind {
	case "media":
		address = a.api + "/v1/media/" + strings.TrimLeft(rest, "/") + "?alt=media"
	case "uri":
		if !googles(rest) {
			return nil, errors.New("Attachment URL is not on a Google HTTPS domain.")
		}
	default:
		return nil, errors.New("Google Chat attachment has no readable download reference.")
	}
	token, err := a.token.Get(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := a.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("Google Chat returned %s while downloading the attachment.", response.Status)
	}
	return response.Body, nil
}
