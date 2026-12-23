package gateway

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// parentCommand is the Slack slash command whose first word names the command to run, as the native Slack app reads it.
const parentCommand = "/icebath"

// Inbound implements wire.Handler. Each event joins its chat's lane, so one chat's events keep their order while the reader goes
// back to the socket; the frame is acknowledged once the event reached its session or was refused for good, and stays
// unacknowledged, for the connector to deliver again, when something kept it from its session.
func (c *conn) Inbound(event wire.Event, taken func(error)) {
	c.enqueue(strings.ToLower(event.Source.Platform)+"\x00"+event.Source.ChatID, func() { c.inbound(event, taken) })
}

// Interrupted implements wire.Handler: a stop the connector routed here cancels the reply running in that chat, and only it.
func (c *conn) Interrupted(session, chatID string) {
	c.mu.Lock()
	last, ok := c.recent.get(chatID)
	c.mu.Unlock()
	if !ok {
		c.link.Log().Debug().Str("session", session).Str("chat", chatID).Msg("The connector interrupted a chat this link has not seen")
		return
	}
	c.link.Receive(gateway.Message{Chat: last.Chat, From: last.From, Stop: true, Mentioned: true})
}

// enqueue runs work after the earlier work of lane, off the socket reader.
func (c *conn) enqueue(lane string, work func()) {
	c.mu.Lock()
	if c.closed {
		// Left unacknowledged: a buffered frame comes back on the next connection.
		c.mu.Unlock()
		return
	}
	queue, running := c.lanes[lane]
	c.lanes[lane] = append(queue, work)
	c.mu.Unlock()
	if running {
		return
	}
	c.group.Go(func() {
		for {
			c.mu.Lock()
			queue := c.lanes[lane]
			if len(queue) == 0 || c.ctx.Err() != nil {
				delete(c.lanes, lane)
				c.mu.Unlock()
				return
			}
			next := queue[0]
			c.lanes[lane] = queue[1:]
			c.mu.Unlock()
			c.run(next)
		}
	})
}

// run does one lane's work. A failure handling one event must not take the agent down or stall the chat: the event stays
// unacknowledged, so the connector delivers it again, and the lane moves on.
func (c *conn) run(work func()) {
	defer func() {
		if failed := recover(); failed != nil {
			c.link.Log().Error().Interface("panic", failed).Msg("Handling a connector delivery failed; it stays unacknowledged for redelivery")
		}
	}()
	work()
}

// inbound delivers one event to the gateway, which calls taken once the event reached its session. Delivery is at least once: after a
// reconnect the connector replays what it buffered, so an event whose chat app message identity was already delivered is dropped
// rather than answered twice.
func (c *conn) inbound(event wire.Event, taken func(error)) {
	platform := c.platformOf(event.Source.Platform)
	id := cmp.Or(event.MessageID, event.Source.MessageID)
	if id != "" && event.Source.ChatID != "" && event.Answer == nil {
		// The chat app joins the identity because one link can front several whose IDs may collide.
		seen := platform + ":" + event.Source.ChatID + ":" + id
		c.mu.Lock()
		replayed := c.seen.has(seen)
		c.seen.put(seen, struct{}{})
		c.mu.Unlock()
		if replayed {
			c.link.Log().Info().Str("chat", c.link.Hashed(event.Source.ChatID)).Str("message", id).Msg("Dropped a replayed connector delivery")
			taken(nil)
			return
		}
	}
	message := c.pick(c.message(platform, event))
	// A prompt answer resolves its prompt and is never also delivered as chat.
	if press, consumed := c.pressed(event.Answer, message); consumed {
		c.deliver(press, taken)
		return
	}
	message.Taken = taken
	c.link.Receive(message)
}

// routable reports whether a chat the connector stamped with profile may be handed to that agent profile: this link's own, or one
// the operator listed under Routed profiles. Any other stamp is kept for egress only and the chat stays in this profile.
func (c *conn) routable(profile string) bool {
	if profile == "" || profile == c.link.Profile() {
		return profile != ""
	}
	return slices.ContainsFunc(c.link.Config.GetStringSlice(connectorconfig.Profiles), func(listed string) bool {
		listed = strings.TrimSpace(listed)
		return listed == "*" || listed == profile
	})
}

// platformOf returns the chat app an event names, falling back to the first fronted one when the connector named none.
func (c *conn) platformOf(named string) string {
	if named = strings.ToLower(strings.TrimSpace(named)); named != "" && named != generic {
		return named
	}
	if primary := c.settings.identities[0].Platform; primary != generic {
		return primary
	}
	return ""
}

// message rebuilds a gateway message from a delivered event and records what the event teaches the link: the chat's egress routing,
// its provenance as a destination, its surrounding context, and for Discord the chat labels and the admitted author.
func (c *conn) message(platform string, event wire.Event) gateway.Message {
	src := event.Source
	id := cmp.Or(event.MessageID, src.MessageID)
	chat := gateway.Chat{Kind: kinded(src.ChatType), Title: src.ChatName, Scope: src.ScopeID, Topic: src.AutoThreadName}
	if src.ParentChatID != "" && src.ThreadID != "" && src.ParentChatID != src.ThreadID {
		chat.ID, chat.Thread = chatID(platform, src.ParentChatID), src.ThreadID
	} else {
		chat.ID, chat.Thread = chatID(platform, src.ChatID), src.ThreadID
	}
	// Native Slack keys each top-level message as a thread of its own, so parallel messages run in parallel sessions. The connector
	// sends top-level messages without a thread, so the link stamps it, unless the operator chose one rolling session per chat.
	if platform == "slack" && chat.Thread == "" && id != "" && c.settings.replyInThread && c.settings.threadSessions {
		chat.Thread = id
	}
	prospective := chat.Thread == "" && src.ProspectiveThread != ""
	if prospective {
		chat.Thread = src.ProspectiveThread
	}
	message := gateway.Message{ID: id, Chat: chat, Text: c.parent(platform, event.Text), Files: c.attachments(event.Media, event.Type),
		From: gateway.Person{ID: src.UserID, Name: src.UserName, Aliases: aliases(src.Handle, src.UserIDAlt)},
		// The connector already decided relevance (mention gating, free-response chats, the owner floor) before delivering.
		Mentioned: true}
	if c.routable(src.Profile) {
		message.Profile = src.Profile
	}
	if src.AutoThread && src.AutoThreadName != "" && chat.Thread != "" && !prospective {
		// The connector's auto-thread policy created this thread: its title follows the session title, through the guarded rename
		// the connector checks against the name it gave the thread.
		message.Titled = src.AutoThreadName
		c.mu.Lock()
		c.threads.put(chat.ID+":"+chat.Thread, src.AutoThreadName)
		c.mu.Unlock()
	}
	if event.ReplyToID != "" || event.Quote != nil {
		message.Reply = &gateway.Quote{ID: event.ReplyToID}
		if event.Quote != nil {
			message.Reply.Text, message.Reply.From, message.Reply.Own = event.Quote.Text, gateway.Person{Name: event.Quote.Author}, event.Quote.Own
		}
	}
	c.learn(platform, src, chat, id, prospective)
	if event.ContextError {
		c.link.Log().Debug().Str("chat", chat.ID).Msg("The connector could not collect the surrounding channel messages for this event")
	}
	c.mu.Lock()
	c.recent.put(src.ChatID, gateway.Message{Chat: chat, From: message.From})
	if len(event.Context) > 0 {
		var remarks []gateway.Message
		for _, remark := range event.Context {
			remarks = append(remarks, gateway.Message{Chat: chat, From: gateway.Person{ID: remark.AuthorID, Name: remark.Author}, Text: remark.Text})
		}
		// Read-only reference for this turn, and for a history backfill of the chat.
		message.Context = remarks
		c.context.put(key(chat), remarks)
	}
	c.mu.Unlock()
	if platform == "discord" {
		c.state.memory.label(src.ScopeID+"/"+src.ChatID, labels{Name: src.ChatName, Topic: src.ChatTopic})
		// The connector delivers a Discord message only to agents whose author check admits its author, so the author is admitted.
		c.apps.admit(c.state, src.UserID)
	}
	return message
}

// learn records the egress routing and provenance an inbound event gives its chat.
func (c *conn) learn(platform string, src wire.Source, chat gateway.Chat, id string, prospective bool) {
	c.mu.Lock()
	route, _ := c.routes.get(chat.ID)
	route.Platform, route.Scope, route.User = cmp.Or(platform, route.Platform), cmp.Or(src.ScopeID, route.Scope), cmp.Or(src.UserID, route.User)
	route.Kind, route.Profile, route.Last = cmp.Or(src.ChatType, route.Kind), cmp.Or(src.Profile, route.Profile), cmp.Or(id, route.Last)
	c.routes.put(chat.ID, route)
	marker := key(chat)
	switch {
	case prospective:
		c.prospective.put(marker, struct{}{})
	case chat.Thread != "":
		// An event from inside the thread proves the thread exists.
		c.prospective.drop(marker)
	}
	c.mu.Unlock()
	c.state.memory.learn(chat.ID, route)
	if chat.Thread != "" && !prospective {
		c.state.memory.attest(chat.ID, chat.ID+":"+chat.Thread)
		return
	}
	c.state.memory.attest(chat.ID)
}

// attachments turns inbound media references into attachments. Connector re-hosts are fetched with the agent's bearer through Fetch and
// expire within the hour, which the gateway's prompt download honors; public chat app URLs pass through as plain links.
func (c *conn) attachments(media []wire.Media, kind string) []gateway.File {
	var out []gateway.File
	for i, m := range media {
		file := gateway.File{Kind: fileKind(m.Kind, m.MIME, m.Filename), Name: filename(m.Filename), MIME: m.MIME, Size: m.Size, Caption: m.Caption}
		if m.Kind == "" && m.MIME == "" && i == 0 {
			// The message type reflects the first attachment's kind.
			if typed := fileKind(kind, "", ""); typed != gateway.Document || kind == "document" {
				file.Kind = typed
			}
		}
		if c.media.Rehosted(m.URL) {
			file.ID = m.URL
		} else {
			c.media.Foreign(m.URL)
			file.URL = m.URL
		}
		out = append(out, file)
	}
	return out
}

// fileKind classifies an attachment from the connector's kind, else its MIME type, else its filename.
func fileKind(kind, mime, name string) string {
	switch strings.ToLower(kind) {
	case "image", "photo":
		return gateway.Image
	case "voice":
		return gateway.Voice
	case "audio":
		return gateway.Audio
	case "video":
		return gateway.Video
	case "animation":
		return gateway.Animation
	case "sticker":
		return gateway.Sticker
	case "document", "file":
		return gateway.Document
	}
	switch head, _, _ := strings.Cut(strings.ToLower(mime), "/"); head {
	case "image":
		if strings.EqualFold(mime, "image/gif") {
			return gateway.Animation
		}
		return gateway.Image
	case "audio":
		return gateway.Audio
	case "video":
		return gateway.Video
	}
	if name != "" {
		return gateway.KindOf(name)
	}
	return gateway.Document
}

// filename keeps the display part of an original filename: no directories, control characters or outer spaces, at most 255 runes.
func filename(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	if name == "." || name == "/" {
		return ""
	}
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name))
	return cut(name, 255)
}

// aliases returns the non-blank alternate identifiers.
func aliases(values ...string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

// parent rewrites the Slack parent command the way the native Slack app does: "/icebath model x" runs /model x, a bare "/icebath"
// shows help, and words that name no command are plain text.
func (c *conn) parent(platform, text string) string {
	if platform != "slack" {
		return text
	}
	word, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	if !strings.EqualFold(word, parentCommand) {
		return text
	}
	if rest = strings.TrimSpace(rest); rest == "" {
		return "/help"
	}
	first, more, _ := strings.Cut(rest, " ")
	first = strings.TrimPrefix(first, "/")
	c.mu.Lock()
	commands := c.commands
	c.mu.Unlock()
	// Before the gateway publishes its commands, the first word is taken as a command.
	if commands == nil || slices.ContainsFunc(commands, func(command gateway.Command) bool { return names(command, first) }) {
		return strings.TrimSpace("/" + first + " " + strings.TrimSpace(more))
	}
	return rest
}

// names reports whether word is the command's name or one of its aliases.
func names(command gateway.Command, word string) bool {
	return strings.EqualFold(command.Name, word) || slices.ContainsFunc(command.Aliases, func(alias string) bool { return strings.EqualFold(alias, word) })
}
