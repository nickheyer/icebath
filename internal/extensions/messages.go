package extensions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Message limits: text length, and posted messages each extension keeps handles for.
const (
	messageText = 4000
	handlesKept = 256
)

// Post is what a Poster did with an extension's message.
type Post struct {
	// Message id in its chat.
	Message string
	// Edited is true when an existing message was replaced in place; Fallback is true when the chat could not edit and a new message was
	// posted instead.
	Edited, Fallback bool
}

// Poster posts and edits extension messages in the conversation a session belongs to. from is the posting extension's name, the identity
// the host installed it under, never the title its manifest chooses. served is false when session is not one this poster reaches, so the
// next poster is asked. A *Refusal error is passed to the extension as its code.
type Poster interface {
	PostMessage(ctx context.Context, cfg *config.Config, session, from, text string) (post Post, served bool, err error)
	EditMessage(ctx context.Context, cfg *config.Config, session, from, message, text string) (Post, error)
}

// posted is a message an extension posted that it may still edit.
type posted struct {
	poster  Poster
	session string
	message string
	at      time.Time
	// mu keeps the operations on one message in order.
	mu sync.Mutex
}

type postKey struct{ profile, extension, handle string }

// postBook remembers the messages extensions posted, by handle.
type postBook struct {
	mu    sync.Mutex
	posts map[postKey]*posted
}

// keep stores p under a new handle, forgetting the extension's oldest handles past handlesKept.
func (b *postBook) keep(profile, extension string, p *posted) string {
	var raw [12]byte
	rand.Read(raw[:])
	handle := hex.EncodeToString(raw[:])
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.posts == nil {
		b.posts = map[postKey]*posted{}
	}
	b.posts[postKey{profile, extension, handle}] = p
	var oldest postKey
	count := 0
	for key, other := range b.posts {
		if key.profile != profile || key.extension != extension {
			continue
		}
		count++
		if oldest.handle == "" || other.at.Before(b.posts[oldest].at) {
			oldest = key
		}
	}
	if count > handlesKept {
		delete(b.posts, oldest)
	}
	return handle
}

// find returns the message posted under handle.
func (b *postBook) find(profile, extension, handle string) (*posted, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.posts[postKey{profile, extension, handle}]
	return p, ok
}

// forget drops every handle of extension in profile, as when it stops.
func (b *postBook) forget(profile, extension string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.posts {
		if key.profile == profile && key.extension == extension {
			delete(b.posts, key)
		}
	}
}

// messageFailed returns a MessagePosted refusal.
func messageFailed(code, detail string) *protocolv1.MessagePosted {
	return &protocolv1.MessagePosted{Error: code, Detail: detail}
}

// messageRefusal turns a poster error into a refusal result.
func messageRefusal(err error) *protocolv1.MessagePosted {
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return messageFailed(refusal.Code, refusal.Detail)
	}
	return messageFailed("send_failed", err.Error())
}

// checkText reports what is wrong with message text, or empty when it can be sent.
func checkText(text string) string {
	if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > messageText {
		return "Message text must be 1 to 4000 characters."
	}
	return ""
}

// postMessage serves PostMessage: it posts into the conversation of the session the extension's current call serves and returns a handle
// for later edits.
func (h *Extensions) postMessage(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	text := request.(*protocolv1.PostMessage).GetText()
	if problem := checkText(text); problem != "" {
		return messageFailed("invalid_message", problem), nil
	}
	session := asker.Session()
	if session == "" {
		return messageFailed("no_conversation", "No session is bound to this request: post from a tool call, hook, or command run for a session."), nil
	}
	if err := asker.Owned(ctx, session); err != nil {
		return messageFailed("no_conversation", "Session "+session+" is not a session of this profile."), nil
	}
	for _, poster := range every[Poster](&h.Registry) {
		post, served, err := poster.PostMessage(ctx, asker.Config, session, asker.Extension.Name, text)
		switch {
		case err != nil:
			return messageRefusal(err), nil
		case !served:
			continue
		}
		handle := h.posts.keep(asker.Config.Profile(), asker.Extension.Name, &posted{poster: poster, session: session, message: post.Message,
			at: time.Now()})
		return &protocolv1.MessagePosted{Ok: true, Handle: handle, Message: post.Message}, nil
	}
	return messageFailed("unavailable", "No conversation in this process can show messages for session "+session+"."), nil
}

// editMessage serves EditMessage: it replaces the text of a message the extension posted, following a reposted message when the chat
// cannot edit.
func (h *Extensions) editMessage(ctx context.Context, asker Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.EditMessage)
	if problem := checkText(asked.GetText()); problem != "" {
		return messageFailed("invalid_message", problem), nil
	}
	p, ok := h.posts.find(asker.Config.Profile(), asker.Extension.Name, asked.GetHandle())
	if !ok {
		return messageFailed("unknown_handle", "No message this extension posted has that handle; handles last until the extension stops."), nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	post, err := p.poster.EditMessage(ctx, asker.Config, p.session, asker.Extension.Name, p.message, asked.GetText())
	if err != nil {
		return messageRefusal(err), nil
	}
	if post.Message != "" {
		p.message = post.Message
	}
	return &protocolv1.MessagePosted{Ok: true, Handle: asked.GetHandle(), Message: p.message, Edited: post.Edited, Fallback: post.Fallback}, nil
}
