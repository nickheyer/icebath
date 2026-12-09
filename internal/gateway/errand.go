package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Things a feature does in a chat of the profile's apps beside the agent's own replies, such as an extension, by the word it names each by
const (
	ErrandPost     = "post"
	ErrandEdit     = "edit"
	ErrandDelete   = "delete"
	ErrandReact    = "react"
	ErrandUnreact  = "unreact"
	ErrandTyping   = "typing"
	ErrandPin      = "pin"
	ErrandUnpin    = "unpin"
	ErrandThread   = "thread"
	ErrandRename   = "rename"
	ErrandTopic    = "topic"
	ErrandDescribe = "describe"
	ErrandHistory  = "history"
	ErrandFiles    = "files"
	ErrandVoice    = "voice"
)

// Every thing a feature may do in a chat, in the order a list of what an app has says them
var Errands = []string{ErrandPost, ErrandFiles, ErrandVoice, ErrandEdit, ErrandDelete, ErrandReact, ErrandUnreact, ErrandTyping, ErrandPin,
	ErrandUnpin, ErrandThread, ErrandRename, ErrandTopic, ErrandDescribe, ErrandHistory}

// What each thing is, as the refusal of an app that has no way to do it says it
var errandWords = map[string]string{ErrandPost: "post messages", ErrandFiles: "post files", ErrandVoice: "post voice messages",
	ErrandEdit: "change messages a bot posted", ErrandDelete: "take messages back", ErrandReact: "mark messages with an emoji",
	ErrandUnreact: "take marks off messages", ErrandTyping: "show that a reply is being written", ErrandPin: "pin messages",
	ErrandUnpin: "unpin messages", ErrandThread: "start threads", ErrandRename: "rename threads", ErrandTopic: "find threads by name",
	ErrandDescribe: "describe a chat", ErrandHistory: "read earlier messages"}

// One thing a feature does in a chat of the profile's apps: the place, by an aim as Post takes it, what it does, and what that takes
type Errand struct {
	Aim  string
	Kind string
	// Message acted on: the one changed, taken back, marked or pinned, the one a thread starts under, the one history reads before
	Message string
	// Text posted or put in place of a message, the emoji of a mark, the name of a thread or a topic
	Text string
	// Files posted, paths of this computer, and whether one audio file goes as a voice message
	Files []string
	Voice bool
	// Messages history reads at most
	Limit int
}

// What came of an errand
type Carried struct {
	Place Place
	// Ids of the messages posted, or of the message acted on
	Sent []string
	// What the app knows of the chat, for describe
	Chat Chat
	// Messages read, newest last, for history
	Messages []Message
}

// The app of the place has no way to do what was asked, a sentence that names the app
type Unable struct{ App, Kind string }

func (u Unable) Error() string {
	return fmt.Sprintf("%s has no way to %s that icebath can use.", u.App, strs.Filled(errandWords[u.Kind], u.Kind))
}

// Most messages history reads at once
const historyMost = 200

// What the app of the connection can do of the errands, in the order Errands says them
func (p Platform) can(conn Connection) []string {
	var out []string
	for _, kind := range Errands {
		if p.has(conn, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// Whether the app of the connection can do the errand
func (p Platform) has(conn Connection, kind string) bool {
	switch kind {
	case ErrandPost:
		return true
	case ErrandFiles:
		return p.MostFiles > 0
	case ErrandVoice:
		return p.VoiceFormat != ""
	case ErrandEdit:
		_, ok := conn.(Editor)
		return ok
	case ErrandDelete:
		_, ok := conn.(Deleter)
		return ok
	case ErrandReact, ErrandUnreact:
		_, ok := conn.(Reactor)
		return ok
	case ErrandTyping:
		_, ok := conn.(Typer)
		return ok
	case ErrandPin, ErrandUnpin:
		_, ok := conn.(Pinner)
		return ok
	case ErrandThread:
		_, ok := conn.(Threader)
		return ok
	case ErrandRename:
		_, ok := conn.(Renamer)
		return ok
	case ErrandTopic:
		_, ok := conn.(Topical)
		return ok
	case ErrandDescribe:
		_, ok := conn.(Describer)
		return ok
	case ErrandHistory:
		_, ok := conn.(Historian)
		return ok
	}
	return false
}

// The place an aim names on the profile's apps and the connection there, which must be up
func (g *Gateway) aimedAt(ctx context.Context, profile, aim string) (*Link, Place, Connection, error) {
	cfg := g.settings(profile)
	link, chat, home, err := g.aimed(ctx, cfg, aim)
	if err != nil {
		return nil, Place{}, nil, err
	}
	platform := link.Platform
	place := Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: target(platform, chat)}
	conn, err := link.connection()
	if err != nil {
		return nil, place, nil, fmt.Errorf("%s is not connected right now.", platform.Title)
	}
	return link, place, conn, nil
}

// What the app of the place an aim names can do of the errands, and the place
func (g *Gateway) Can(ctx context.Context, profile, aim string) (Place, []string, error) {
	link, place, conn, err := g.aimedAt(ctx, profile, aim)
	if err != nil {
		return place, nil, err
	}
	return place, link.Platform.can(conn), nil
}

// Does one errand in the place an aim names on the profile's apps, through the connection of its app as the agent's own replies go: what
// is posted checked as the agent's posts are, the files of this computer as the profile's guards and what may go to a chat allow. Text
// put in the chat, the words of a message changed or the name of a thread, has every secret in it masked, as all text a chat is sent
// has. An app with no way to do it answers an Unable
func (g *Gateway) Carry(ctx context.Context, profile string, errand Errand) (Carried, error) {
	link, place, conn, err := g.aimedAt(ctx, profile, errand.Aim)
	if err != nil {
		return Carried{Place: place}, err
	}
	out := Carried{Place: place}
	platform, chat := link.Platform, place.Chat
	kind := errand.Kind
	if kind == ErrandPost && len(errand.Files) > 0 {
		kind = ErrandFiles
		if errand.Voice {
			kind = ErrandVoice
		}
	}
	if !platform.has(conn, kind) {
		return out, Unable{App: platform.Title, Kind: kind}
	}
	needs := func(what string, given string) error {
		if strings.TrimSpace(given) == "" {
			return fmt.Errorf("Give the %s to %s.", what, errandWords[errand.Kind])
		}
		return nil
	}
	switch errand.Kind {
	case ErrandPost:
		markdown := errand.Text
		for _, path := range errand.Files {
			markdown += "\nMEDIA:" + path
		}
		if errand.Voice {
			markdown += "\n" + asVoice
		}
		if strings.TrimSpace(markdown) == "" {
			return out, errors.New("A post needs text or a file.")
		}
		posted, err := g.Post(ctx, profile, "", errand.Aim, markdown)
		out.Place, out.Sent = posted.Place, posted.Sent.IDs
		return out, err
	case ErrandEdit:
		if err := needs("message", errand.Message); err != nil {
			return out, err
		}
		out.Sent = []string{errand.Message}
		text := platform.render(terminal.RedactChat(link.Config, errand.Text))
		return out, conn.(Editor).Edit(ctx, chat, errand.Message, Outgoing{Text: text})
	case ErrandDelete:
		if err := needs("message", errand.Message); err != nil {
			return out, err
		}
		out.Sent = []string{errand.Message}
		return out, conn.(Deleter).Delete(ctx, chat, errand.Message)
	case ErrandReact, ErrandUnreact:
		if err := needs("emoji", errand.Text); err != nil {
			return out, err
		}
		marked, message, err := g.Mark(ctx, profile, errand.Aim, errand.Message, errand.Text, errand.Kind == ErrandUnreact)
		out.Place, out.Sent = marked, []string{message}
		return out, err
	case ErrandTyping:
		return out, conn.(Typer).Typing(ctx, chat)
	case ErrandPin, ErrandUnpin:
		if err := needs("message", errand.Message); err != nil {
			return out, err
		}
		out.Sent = []string{errand.Message}
		if errand.Kind == ErrandUnpin {
			return out, conn.(Pinner).Unpin(ctx, chat, errand.Message)
		}
		return out, conn.(Pinner).Pin(ctx, chat, errand.Message)
	case ErrandThread:
		thread, err := conn.(Threader).Thread(ctx, chat, errand.Message, terminal.RedactChat(link.Config, errand.Text))
		if err == nil {
			out.Place.Chat, out.Place.Target = thread, target(platform, thread)
		}
		return out, err
	case ErrandRename:
		if err := needs("name", errand.Text); err != nil {
			return out, err
		}
		return out, conn.(Renamer).Rename(ctx, chat, "", terminal.RedactChat(link.Config, errand.Text))
	case ErrandTopic:
		if err := needs("name", errand.Text); err != nil {
			return out, err
		}
		// A topic of the name is made where the chat has none, so the name is masked as a name the chat is shown
		topic, err := conn.(Topical).Topic(ctx, chat, terminal.RedactChat(link.Config, errand.Text))
		if err == nil {
			out.Place.Chat, out.Place.Target = topic, target(platform, topic)
		}
		return out, err
	case ErrandDescribe:
		described, err := conn.(Describer).Describe(ctx, chat.ID)
		out.Chat = described
		return out, err
	case ErrandHistory:
		limit := errand.Limit
		if limit <= 0 {
			limit = 50
		}
		out.Messages, err = conn.(Historian).History(ctx, chat, min(limit, historyMost), errand.Message)
		return out, err
	}
	return out, fmt.Errorf("%q is not a supported chat action. Use one of %s.", errand.Kind, strings.Join(Errands, ", "))
}

// Puts a message into the session of the chat the aim names as if the user who last wrote there had sent it: what the profile lets
// in, its rules and the routing of the chat decide what comes of it, as for any message that arrives. Who put it is logged. Refused where
// nobody the profile knows wrote in that chat yet
func (g *Gateway) Inject(ctx context.Context, profile, aim, text, by string) (Place, error) {
	cfg := g.settings(profile)
	link, chat, home, err := g.aimed(ctx, cfg, aim)
	if err != nil {
		return Place{}, err
	}
	platform := link.Platform
	place := Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: target(platform, chat)}
	if strings.TrimSpace(text) == "" {
		return place, errors.New("A message put into a chat needs text.")
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var person Person
	var newest time.Time
	for _, r := range routes {
		r.mu.Lock()
		if r.Profile == cfg.Profile() && r.Platform == platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread &&
			r.User.ID != "" && !r.Updated.Before(newest) {
			person, newest = r.User, r.Updated
		}
		r.mu.Unlock()
	}
	if person.ID == "" {
		return place, fmt.Errorf("No one has written in that %s chat yet, so the message can't be sent on a user's behalf.", platform.Title)
	}
	link.Log().Info().Str("chat", chat.ID).Str("by", by).Msg("A message was put into a chat's session as if its person had sent it")
	link.Receive(Message{Chat: chat, From: person, Text: text, Mentioned: true, Time: time.Now()})
	return place, nil
}
