package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Errand action names supported by Gateway.Carry and Gateway.Can.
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

// Errands lists all supported errand actions in display order.
var Errands = []string{ErrandPost, ErrandFiles, ErrandVoice, ErrandEdit, ErrandDelete, ErrandReact, ErrandUnreact, ErrandTyping, ErrandPin,
	ErrandUnpin, ErrandThread, ErrandRename, ErrandTopic, ErrandDescribe, ErrandHistory}

// errandWords returns the verb phrase error messages use for an errand action, and an empty string when the action is unknown.
func errandWords(kind string) string {
	switch kind {
	case ErrandPost:
		return "post messages"
	case ErrandFiles:
		return "post files"
	case ErrandVoice:
		return "post voice messages"
	case ErrandEdit:
		return "edit bot messages"
	case ErrandDelete:
		return "delete messages"
	case ErrandReact:
		return "react to messages"
	case ErrandUnreact:
		return "remove reactions"
	case ErrandTyping:
		return "send typing indicators"
	case ErrandPin:
		return "pin messages"
	case ErrandUnpin:
		return "unpin messages"
	case ErrandThread:
		return "start threads"
	case ErrandRename:
		return "rename threads"
	case ErrandTopic:
		return "find threads by name"
	case ErrandDescribe:
		return "describe a chat"
	case ErrandHistory:
		return "read message history"
	}
	return ""
}

// Errand describes a non-reply chat action performed via Gateway.Carry.
type Errand struct {
	Aim  string
	Kind string
	// Target message ID for edits, deletions, reactions, pins, thread creation, or history pagination.
	Message string
	// Message text, edit replacement text, reaction emoji, or thread/topic name.
	Text string
	// Local file paths to upload. Voice sends a single audio file as a voice message.
	Files []string
	Voice bool
	// Maximum messages to return for ErrandHistory.
	Limit int
}

// Carried is the outcome of Gateway.Carry.
type Carried struct {
	Place Place
	// Message IDs created or modified.
	Sent []string
	// Chat metadata returned by ErrandDescribe.
	Chat Chat
	// Messages returned by ErrandHistory, oldest first.
	Messages []Message
}

// Unable indicates that the target platform does not support the requested errand.
type Unable struct{ App, Kind string }

func (u Unable) Error() string {
	return fmt.Sprintf("%s cannot %s.", u.App, strs.Filled(errandWords(u.Kind), u.Kind))
}

// historyMost caps the number of messages returned by ErrandHistory.
const historyMost = 200

// can returns the errand actions supported by p and conn in Errands order.
func (p Platform) can(conn Connection) []string {
	var out []string
	for _, kind := range Errands {
		if p.has(conn, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// has reports whether p and conn support the named errand.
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

// aimedAt resolves aim to a connected link, place, and live connection.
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

// Can returns the resolved destination and supported errand actions for aim.
func (g *Gateway) Can(ctx context.Context, profile, aim string) (Place, []string, error) {
	link, place, conn, err := g.aimedAt(ctx, profile, aim)
	if err != nil {
		return place, nil, err
	}
	return place, link.Platform.can(conn), nil
}

// Carry executes a chat errand on the target platform, enforcing file guards and secret redaction.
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
			return fmt.Errorf("Missing %s to %s.", what, errandWords(errand.Kind))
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
			return out, errors.New("A post requires text or a file.")
		}
		// An extension's post tells the chat about a file it could not send, since the errand answer has no place for it.
		posted, err := g.posting(ctx, profile, "", errand.Aim, markdown, sending{})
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
		// Topic may create a new topic, so redact any secrets in its name.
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
	return out, fmt.Errorf("%q is not a supported chat action. Valid actions: %s.", errand.Kind, strings.Join(Errands, ", "))
}

// Sends a synthetic user message into aim's session on behalf of the latest sender in that chat.
func (g *Gateway) Inject(ctx context.Context, profile, aim, text, by string) (Place, error) {
	return g.InjectSession(ctx, profile, aim, "", text, by)
}

// Sends a synthetic user message into a chat session, preserving chat metadata and per-user session ownership when session is set.
func (g *Gateway) InjectSession(ctx context.Context, profile, aim, session, text, by string) (Place, error) {
	cfg := g.settings(profile)
	var (
		link *Link
		chat Chat
		home bool
		err  error
	)
	if strings.TrimSpace(aim) == "" && session != "" {
		r := g.routeOf(cfg.Profile(), session)
		if r == nil {
			return Place{}, fmt.Errorf("Session %s is not linked to a chat any more, so the message was not injected.", session)
		}
		r.mu.Lock()
		app, at := r.Platform, r.Chat
		r.mu.Unlock()
		platform, ok := g.Platform(cfg, app)
		if !ok {
			return Place{}, fmt.Errorf("Session %s uses a chat app that is not available.", session)
		}
		link, ok = g.linked(cfg.Profile(), platform.Name)
		if !ok {
			return Place{}, fmt.Errorf("%s is not connected in this icebath instance, so messages cannot be sent there.", platform.Title)
		}
		if !g.borrows(link, at) {
			return Place{}, errBorrowed(link)
		}
		if homeChat, homeErr := g.address(cfg, platform, ""); homeErr == nil && homeChat.ID == at.ID && homeChat.Thread == at.Thread {
			home = true
		}
		chat = at
	} else {
		link, chat, home, err = g.aimed(ctx, cfg, aim)
		if err != nil {
			return Place{}, err
		}
	}
	platform := link.Platform
	place := Place{App: platform.Name, AppTitle: platform.Title, Chat: chat, Home: home, Target: target(platform, chat)}
	if strings.TrimSpace(text) == "" {
		return place, errors.New("Injected message requires non-empty text.")
	}
	g.mu.Lock()
	routes := make([]*route, 0, len(g.routes))
	for _, r := range g.routes {
		routes = append(routes, r)
	}
	g.mu.Unlock()
	var (
		person   Person
		seen     Chat
		routeKey string
		newest   time.Time
	)
	for _, r := range routes {
		r.mu.Lock()
		if r.Profile == cfg.Profile() && r.Platform == platform.Name && r.Chat.ID == chat.ID && r.Chat.Thread == chat.Thread &&
			r.User.ID != "" && r.moved == "" && (session == "" || r.Session == session) && !r.Updated.Before(newest) {
			person, seen, routeKey, newest = r.User, r.Chat, r.Key, r.Updated
		}
		r.mu.Unlock()
	}
	if person.ID == "" {
		if session != "" {
			return place, fmt.Errorf("Session %s is not linked to that %s chat any more, so the message was not injected.", session,
				platform.Title)
		}
		return place, fmt.Errorf("No user has sent a message in that %s chat yet, so the message cannot be attributed to a sender.", platform.Title)
	}
	// Applies kind, title, scope, and topic from the matched route so group policies, scope routing, and session keying apply.
	chat.Kind, chat.Title, chat.Scope = cmp.Or(seen.Kind, chat.Kind), cmp.Or(seen.Title, chat.Title), cmp.Or(seen.Scope, chat.Scope)
	chat.Topic = cmp.Or(seen.Topic, chat.Topic)
	place.Chat = chat
	place.Target = cmp.Or(target(platform, chat), place.Target)
	if !g.running() || g.winding() || link.ctx.Err() != nil {
		return place, errors.New("Chat apps are stopping in this icebath instance, so the message was not injected.")
	}
	// A paused profile starts no reply, and nobody typed this message, so the caller hears it instead of the chat.
	if g.paused.holds(cfg.Profile()) {
		return place, fmt.Errorf("The profile %s is paused, so the message was not injected. Resume it with /unpause, then try again.",
			cfg.Profile())
	}
	// A caller injects into its own profile's sessions only: a chat whose messages a profile route hands to another profile has its
	// conversation there, and the session this profile once held for it is not the chat's any more.
	if elsewhere := landsIn(link, chat, person); elsewhere != "" {
		return place, fmt.Errorf("Messages %s writes in that %s chat are routed to the profile %s, so the message was not injected "+
			"from the profile %s.", strs.Filled(person.Name, person.ID), platform.Title, elsewhere, cfg.Profile())
	}
	// The message runs as the chat's last sender, so that sender must be let in today by what the settings say, not by a role the
	// chat app reported with an earlier message. A refusal goes to the caller: the chat gets no denial or pairing reply for a
	// message nobody there wrote.
	if !g.Admits(ctx, link.intake(), platform.Name, chat, unroled(person)) {
		return place, fmt.Errorf("%s is not allowed to message the agent in that %s chat any more, so the message was not injected.",
			strs.Filled(person.Name, person.ID), platform.Title)
	}
	link.Log().Info().Str("chat", link.Hashed(chat.ID)).Str("by", by).Msg("Injected synthetic message into chat session")
	// The message runs as the chat's last sender, whose access is checked again like for a message they wrote, but it is text for
	// the agent only: the opening line keeps it from being a command, a reset word or the person's own words, and the receive path
	// never takes it for an answer to a prompt. It waits behind a running reply instead of steering or stopping it.
	by = strs.Filled(strs.Line(by), "an integration")
	injected := Message{Chat: chat, From: person, Text: fmt.Sprintf(injectedNote, by) + "\n\n" + text, Mentioned: true, Time: time.Now(),
		injected: true, by: by, Waits: true}
	if session != "" {
		injected.routeKey = routeKey
	}
	link.Receive(injected)
	return place, nil
}

// injectedNote opens a message an extension or another caller injected into a chat's session, so neither the agent nor the gateway
// takes it for something the person typed.
const injectedNote = "[Message from %s, sent into this chat's session by an integration. The person did not type it.]"

// landsIn returns the profile other than link's own that a message person writes in chat is handed to, or empty when it stays with
// link's profile. A link lent to a profile cannot tell what a transport that routes by itself would choose, so only a route in the
// settings of the connection's own profile that names a third profile counts there.
func landsIn(link *Link, chat Chat, person Person) string {
	written := Message{Chat: chat, From: person}
	if link.parent == nil {
		return routeTarget(link, written)
	}
	if target := routeTarget(link.parent, written); target != "" && target != link.Profile() {
		return target
	}
	return ""
}

// unroled returns person without the roles the chat app reported with their last message: nobody can say they still hold them.
func unroled(person Person) Person {
	person.Roles = nil
	return person
}
