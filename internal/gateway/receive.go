package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// commandStop interrupts the active reply immediately before passing through to the agent.
// Reset commands are handled directly in routing.go.
const commandStop = "stop"

// kindOf maps a gateway chat kind to its access package constant.
func kindOf(kind string) string {
	switch kind {
	case Group:
		return access.Group
	case Channel:
		return access.Channel
	}
	return access.Direct
}

// receive processes an inbound message: preparing opened chats, routing button presses,
// enforcing access control, and forwarding allowed messages to the chat's session.
func (g *Gateway) receive(link *Link, message Message) {
	// Use the profile's or sender's language until the session is resolved.
	ctx := lang.With(link.ctx, g.language(link.ctx, link.Config, "", message.From))
	// Prepare the session when a user opens a chat before sending a message.
	if message.opening {
		g.ready(ctx, link, message)
		return
	}
	// Handle retracted messages without replying.
	if message.Withdrawn {
		g.withdrawn(ctx, link, message)
		return
	}
	// Handle reactions without replying.
	if message.Reaction != nil {
		g.reacted(ctx, g.routed(link, message), message)
		return
	}
	// Notify chat event hooks when an allowed sender edits a message.
	if message.Edited && link.Lets(message.Chat, message.From) {
		g.event(ctx, link, "message_edited", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
			"message_id": message.ID, "user_id": message.From.ID, "text": message.Text, "edited_at": message.Time.UTC().Format(time.RFC3339)})
	}
	// Ignore edits to messages already delivered to a session.
	if message.Edited && !g.reworded(ctx, link, message) {
		return
	}
	// Run pre-admission hooks; spoken room audio is dispatched after transcription.
	if !message.Spoken {
		var goes bool
		if message, goes = g.dispatched(ctx, link, message); !goes {
			return
		}
	}
	decision := g.access.Admit(ctx, link.Config, admission(link, message))
	if decision.Verdict != access.Allow {
		// Discard unauthorized room audio silently.
		if message.Spoken {
			discard(message.Files)
			return
		}
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, "")
		}
		// Record unaddressed messages from allowed senders for chat context.
		if decision.Unaddressed {
			answering := g.routed(link, message)
			g.met(ctx, answering, message.Chat, message.From)
			g.overhear(ctx, answering, message)
		}
		if reply := strings.TrimSpace(decision.Reply); reply != "" && decision.Verdict != access.Ignore {
			if err := g.reply(ctx, link, message, reply, false); err != nil {
				link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to send denial or pairing reply")
			}
		}
		return
	}
	// Dispatch plugin button presses to their owning registrant.
	if g.acted(ctx, link, message) {
		return
	}
	// Transcribe room audio into message text; drop empty or duplicate speech.
	if message.Spoken {
		heard, ok := g.overheard(ctx, link, message)
		if !ok {
			return
		}
		if message, ok = g.dispatched(ctx, link, heard); !ok {
			return
		}
	}
	// Handle platform-specific commands on the originating connection.
	if g.commanded(ctx, link, message) {
		g.reached(link, nil, message.Chat, message.ID)
		return
	}
	// Switch to the target profile's link if a profile route matches.
	link = g.routed(link, message)
	// Cache allowed sender metadata for reply mentions.
	g.met(ctx, link, message.Chat, message.From)
	// Attach a recently parked voice message if the user only mentioned the bot.
	if voice, ok := g.claimed(link, message); ok {
		message = voice
	}
	if err := g.converse(ctx, link, message, decision.Named, decision.Commands); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to handle chat message")
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, strs.Full(err.Error()))
			return
		}
		if err := g.reply(ctx, link, message, strs.Full(err.Error()), false); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to send error reply to user")
		}
	}
}

// admission builds an access.Request from an incoming message.
func admission(link *Link, message Message) access.Request {
	var known []string
	if message.Chat.Title != "" {
		known = append(known, message.Chat.Title)
	}
	return access.Request{Platform: link.Platform.Name, Chat: message.Chat.ID, Kind: kindOf(message.Chat.Kind),
		Thread: message.Chat.Thread, User: message.From.ID, Aliases: message.From.Aliases, Name: message.From.Name, Bot: message.From.Bot,
		Mentioned: message.Mentioned || message.Press != nil, Roles: message.From.Roles, ChatAliases: known, Text: message.Text,
		Joined: message.Joined, Others: message.Others, Trusted: link.Platform.Access.Trusted}
}

// acknowledge responds to a button press on platforms that require acknowledgment.
func (g *Gateway) acknowledge(ctx context.Context, link *Link, press Press, text string) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	if acknowledger, ok := conn.(Acknowledger); ok {
		acknowledger.Acknowledge(ctx, press, text)
	}
}

// acted forwards a non-prompt button press to its owning registrant, returning true if handled.
func (g *Gateway) acted(ctx context.Context, link *Link, message Message) bool {
	if message.Press == nil || ours(message.Press.Data) {
		return false
	}
	actions, ok := g.actor(message.Press.Data)
	if !ok {
		return false
	}
	conn, err := link.connection()
	if err != nil {
		return true
	}
	answering := g.routed(link, message)
	told, err := actions.Act(ctx, Action{Profile: answering.Profile(), App: link.Platform.Name, Chat: message.Chat, From: message.From,
		Press: *message.Press, Connection: conn})
	if err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to handle plugin button press")
		told = strs.Full(err.Error())
	}
	g.acknowledge(ctx, link, *message.Press, told)
	return true
}

// ready prepares or loads the session for a newly opened chat without notifying the agent or posting.
func (g *Gateway) ready(ctx context.Context, link *Link, message Message) {
	if _, ok := g.agent(); !ok || !g.access.Opens(ctx, link.Config, admission(link, message)) {
		return
	}
	link = g.routed(link, message)
	g.met(ctx, link, message.Chat, message.From)
	r, err := g.route(ctx, link, message)
	if err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to prepare session for opened chat")
		return
	}
	started, err := g.settle(ctx, link, r, time.Now())
	if err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to settle session for opened chat")
		return
	}
	r.mu.Lock()
	r.Opened = time.Now()
	if started != "" {
		r.Started = started
	}
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to save opened chat route")
	}
	g.followed(link, r, false)
}

// command extracts the lowercase slash command name (stripping any @bot suffix) and its arguments.
func command(text string) (word, rest string) {
	word, rest = spelled(text)
	return strings.ToLower(word), rest
}

// spelled extracts the slash command name in its original case and its remaining arguments.
func spelled(text string) (word, rest string) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", text
	}
	end := strings.IndexFunc(text, unicode.IsSpace)
	if end < 0 {
		end = len(text)
	}
	word, _, _ = strings.Cut(text[1:end], "@")
	return word, strings.TrimSpace(text[end:])
}

// converse handles commands, resets, prompts, questions, and sends user messages to the chat's session.
// named indicates whether the bot was addressed; commands restricts runnable commands (nil allows all).
func (g *Gateway) converse(ctx context.Context, link *Link, message Message, named bool, commands []string) error {
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	// Attach sender identity to context for commands such as /pause.
	ctx = slash.WithBy(ctx, writer(link, message.From))
	chat, thread := g.threaded(ctx, link, message)
	message.Chat = chat
	r, err := g.route(ctx, link, message)
	if err != nil {
		return err
	}
	// Apply session, profile, or sender language.
	ctx = g.inLanguage(ctx, link, r, message.From)
	if thread != "" {
		// Record host-created threads so their titles track session title updates.
		r.mu.Lock()
		r.Threaded, r.Titled = true, thread
		r.mu.Unlock()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save chat thread state")
		}
	}
	if message.Press != nil {
		return g.pressed(ctx, link, r, agent, message)
	}
	if message.Stop {
		r.mu.Lock()
		session := r.Session
		r.mu.Unlock()
		return agent.Stop(ctx, session)
	}
	if resets(link.Config, message.Text) {
		if _, err := g.renew(ctx, link, r, "", sessions.EndReset); err != nil {
			return err
		}
		g.followed(link, r, true)
		g.tell(g.inLanguage(ctx, link, r, message.From), link, r,
			"Started a new session. Your previous session is saved; use /resume to return to it.")
		return nil
	}
	// Reconcile session lifecycle changes before processing the message.
	started, err := g.settle(ctx, link, r, time.Now())
	if err != nil {
		return err
	}
	// Refresh language if settling rotated to a new session.
	ctx = g.inLanguage(ctx, link, r, message.From)
	r.mu.Lock()
	kept := r.Started
	r.Started = ""
	r.mu.Unlock()
	if kept != "" {
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save chat route")
		}
	}
	if started = cmp.Or(started, kept); started != "" {
		g.tell(ctx, link, r, started)
	}
	word, rest := spelled(message.Text)
	if strings.EqualFold(word, commandStop) {
		r.mu.Lock()
		session := r.Session
		r.mu.Unlock()
		if err := agent.Stop(ctx, session); err != nil {
			return err
		}
	}
	// Check if a bare yes or no answers a pending approval prompt.
	if g.spoken(ctx, link, r, agent, message) {
		return nil
	}
	if answered, err := g.answer(ctx, link, r, agent, message); answered || err != nil {
		return err
	}
	// Drop non-command messages while paused, notifying the chat once per pause.
	if word == "" && g.pausing(ctx, link, message) {
		return nil
	}
	// Allow profile hooks to consume non-command messages.
	if word == "" && g.consumed(ctx, link, r, message) {
		return nil
	}
	files, problems := g.take(ctx, link, message.Files)
	// Transcribe voice attachments into text for the agent.
	heard := g.listen(ctx, link, message, files)
	spoke := message.Spoken || len(heard) > 0
	said := Said{Text: wording(message, files, problems, heard, g.shown(link.Config), true), ID: message.ID, Files: files, Known: answers(link.Config),
		Commands: commands, Grace: link.Config.GetDuration(gatewayconfig.FollowupGrace), Spoken: spoke, Cut: message.Cut, Waits: message.Waits,
		Platform: link.Platform.Name, From: message.From, ChatType: cmp.Or(message.Chat.Kind, Direct)}
	if word != "" {
		// Strip reply quotes and @bot suffixes from slash commands so server command matching works.
		typed := message
		typed.Reply, typed.Text = nil, strings.TrimSpace("/"+word+" "+rest)
		said.Text = wording(typed, files, problems, heard, g.shown(link.Config), true)
	}
	if strings.TrimSpace(said.Text) == "" {
		return nil
	}
	// Commands always require a response unless chat rules explicitly allow silence.
	named = named || word != ""
	// Prepend recent group context and room notices to non-command messages.
	if word == "" {
		// Preserve raw typed text separately from prepended context.
		said.Typed = strings.TrimSpace(message.Text)
		written := said.Text
		if context := g.recall(ctx, link, r, message, worth(message, files, problems, heard, g.shown(link.Config))); context != "" {
			said.Text = context + "\n\n" + said.Text
		}
		// Include a voice room notice whenever the active room changes.
		if room := g.roomed(ctx, link, r); room != "" {
			said.Text = room + "\n\n" + said.Text
		}
		if said.Text != written {
			said.Written = written
		}
	}
	// Route responses to ephemeral commands back through the private channel.
	r.mu.Lock()
	r.private = ""
	if message.Private && word != "" {
		r.private = message.ID
	}
	r.mu.Unlock()
	// Record attached files so bare mentions in replies do not re-upload them.
	g.answering(ctx, link, r, files)
	session := g.asked(ctx, link, r, agent, message.ID, named, spoke)
	g.followed(link, r, true)
	// Apply the resolved session's language.
	ctx = g.inLanguage(ctx, link, r, message.From)
	// Compact oversized sessions before running non-command turns.
	if word == "" {
		g.shorten(ctx, link, r, agent, session)
	}
	// Re-resolve the route if the session moved to another profile during preparation.
	r.mu.Lock()
	moved := r.moved
	r.mu.Unlock()
	if moved != "" {
		if r, err = g.route(ctx, link, message); err != nil {
			return err
		}
		r.mu.Lock()
		r.private = ""
		if message.Private && word != "" {
			r.private = message.ID
		}
		r.mu.Unlock()
		g.answering(ctx, link, r, files)
		session = g.asked(ctx, link, r, agent, message.ID, named, spoke)
		g.followed(link, r, true)
		ctx = g.inLanguage(ctx, link, r, message.From)
	}
	err = agent.Send(ctx, session, said)
	if errors.Is(err, sessions.ErrNotFound) {
		// Recreate the session if it was deleted externally.
		if _, err = g.renew(ctx, link, r, session, sessions.EndReset); err != nil {
			return err
		}
		session = g.asked(ctx, link, r, agent, message.ID, named, spoke)
		g.followed(link, r, true)
		ctx = g.inLanguage(ctx, link, r, message.From)
		err = agent.Send(ctx, session, said)
	}
	// Skip the working reaction on commands since most complete immediately without a tracked reply.
	if err == nil && word == "" {
		g.working(ctx, link, r, message.ID)
	}
	return err
}

// Status reaction emojis applied to user messages.
const (
	markWorking = "👀"
	markDone    = "✅"
	markFailed  = "❌"
)

// working adds the in-progress reaction to message if reactions are enabled.
func (g *Gateway) working(ctx context.Context, link *Link, r *route, message string) {
	if message == "" || !link.Config.GetBool(gatewayconfig.Reactions(link.Platform.Name)) {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	reactor, ok := conn.(Reactor)
	if !ok {
		return
	}
	g.finished(ctx, link, r)
	if reactor.React(ctx, r.chat(), message, markWorking) == nil {
		r.mu.Lock()
		r.marked = message
		r.mu.Unlock()
	}
}

// finished replaces the in-progress reaction with the completion reaction.
func (g *Gateway) finished(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	message := r.marked
	r.marked = ""
	r.mu.Unlock()
	conn, err := link.connection()
	if err != nil {
		return
	}
	// Signal end-of-reply for platforms that buffer complete responses.
	if finisher, ok := conn.(Finisher); ok {
		finisher.Finished(ctx, r.chat())
	}
	if message == "" {
		return
	}
	if reactor, ok := conn.(Reactor); ok {
		reactor.Unreact(ctx, r.chat(), message, markWorking)
		reactor.React(ctx, r.chat(), message, markDone)
	}
}

// failed replaces the in-progress reaction with the failure reaction.
func (g *Gateway) failed(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	message := r.marked
	r.marked = ""
	r.mu.Unlock()
	if message == "" {
		return
	}
	conn, err := link.connection()
	if err != nil {
		return
	}
	if reactor, ok := conn.(Reactor); ok {
		reactor.Unreact(ctx, r.chat(), message, markWorking)
		reactor.React(ctx, r.chat(), message, markFailed)
	}
}

// wording formats a user message with reply quotes, sender attribution, attachments, and voice transcripts.
// at maps local file paths to what the agent sees; read inlines small text document contents.
func wording(message Message, files []File, problems []string, heard map[string]hearing, at func(path string) string, read bool) string {
	if at == nil {
		at = func(path string) string { return path }
	}
	var lines []string
	if reply := message.Reply; reply != nil && strings.TrimSpace(reply.Text) != "" && !reply.Own {
		from := strs.Filled(reply.From.Name, reply.From.ID)
		quote := strs.Line(contexts.Unmarked(reply.Text))
		if from != "" {
			lines = append(lines, fmt.Sprintf("[Replying to %s: %q]", from, quote))
		} else {
			lines = append(lines, fmt.Sprintf("[Replying to: %q]", quote))
		}
	} else if reply != nil && reply.Own && strings.TrimSpace(reply.Text) != "" {
		lines = append(lines, fmt.Sprintf("[Replying to your message: %q]", strs.Line(contexts.Unmarked(reply.Text))))
	}
	text := strings.TrimSpace(message.Text)
	if message.Chat.Kind != Direct && message.Chat.Kind != "" {
		if name := strs.Filled(message.From.Name, message.From.ID); name != "" && text != "" && !strings.HasPrefix(text, "/") {
			text = "[" + name + "] " + text
		}
	}
	if text != "" {
		lines = append(lines, text)
	}
	for _, file := range files {
		// Include voice transcription if available.
		if made, listened := heard[file.Path]; listened && file.Kind == Voice {
			lines = append(lines, made.line("The user", at(file.Path)))
			continue
		}
		what := "a file"
		switch file.Kind {
		case Image, Sticker:
			what = "an image"
		case Voice:
			what = "a voice message"
		case Audio:
			what = "an audio file"
		case Video, Animation:
			what = "a video"
		}
		line := fmt.Sprintf("[The user sent %s, kept at %s", what, at(file.Path))
		// Include the original filename for document attachments.
		if file.Kind == Document && strings.TrimSpace(file.Name) != "" {
			line = fmt.Sprintf("[The user sent the file %s, kept at %s", strs.Line(file.Name), at(file.Path))
		}
		// Inline small text document contents after the caption.
		words := ""
		if read && file.Kind == Document {
			words, _ = mediacache.Text(mediacache.Kept{Path: file.Path, Kind: mediacache.Document, MIME: file.MIME, Size: file.Size})
			words = strings.TrimRight(words, " \t\r\n")
		}
		if strings.TrimSpace(words) != "" {
			line += ", which says what follows"
		}
		line += "]"
		if caption := strings.TrimSpace(file.Caption); caption != "" && caption != strings.TrimSpace(message.Text) {
			line += " " + caption
		}
		if strings.TrimSpace(words) != "" {
			line += "\n" + words
		}
		lines = append(lines, line)
	}
	for _, problem := range problems {
		lines = append(lines, "["+problem+"]")
	}
	return strings.Join(lines, "\n\n")
}
