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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	} `json:"annotations"`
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

// event parses a message or button click event and forwards it to the gateway link, ignoring other lifecycle events.
func (a *app) event(data []byte) {
	var e event
	if json.Unmarshal(data, &e) != nil {
		return
	}
	var message *chatMessage
	where, who, pressed := e.Space, e.User, parameters(nil)
	switch {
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
		return
	}
	if where.Name == "" {
		where = message.Space
	}
	chat := place(where, message.Thread.Name)
	if pressed != nil {
		if data := pressed["icebath"]; data != "" && chat.ID != "" {
			a.link.Receive(gateway.Message{ID: strs.Random(12), Chat: chat, From: from(who),
				Press: &gateway.Press{Data: data, Message: message.Name}})
		}
		return
	}
	sender := message.Sender
	if sender.Name == "" {
		sender = who
	}
	if chat.ID == "" || sender.Type == "BOT" {
		return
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
	for _, annotation := range message.Annotations {
		if annotation.Type == "USER_MENTION" && annotation.Mention.User.Type == "BOT" {
			out.Mentioned = true
		}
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
		return
	}
	a.link.Receive(out)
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
