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

// Command that stops the reply being written at once, as a chat has no other way to: the message then goes on to the agent as any
// command does, where the command of the server of that name stops what else works for the session. The words that start a chat over
// are answered by the chat itself (routing.go)
const commandStop = "stop"

// The kind of chat as the access engine names it
func kindOf(kind string) string {
	switch kind {
	case Group:
		return access.Group
	case Channel:
		return access.Channel
	}
	return access.Direct
}

// What comes of a message that arrived: a chat opened has its session readied, a pressed button answers its prompt or goes to the
// registrant that posted it, a message the profile does not let in is dropped or told so, and any other goes to the session its chat
// talks to
func (g *Gateway) receive(link *Link, message Message) {
	// What is done for the message speaks the language the profile chose, otherwise the one the app says its writer uses, until its session
	// is known
	ctx := lang.With(link.ctx, g.language(link.ctx, link.Config, "", message.From))
	// A chat its person opened before writing there has its session readied, and nothing more
	if message.opening {
		g.ready(ctx, link, message)
		return
	}
	// A message taken back is no message to answer
	if message.Withdrawn {
		g.withdrawn(ctx, link, message)
		return
	}
	// A reaction is no message to answer either
	if message.Reaction != nil {
		g.reacted(ctx, g.routed(link, message), message)
		return
	}
	// A message changed is told to the hooks of the events of chat apps, from someone the profile lets in there
	if message.Edited && link.Lets(message.Chat, message.From) {
		g.event(ctx, link, "message_edited", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
			"message_id": message.ID, "user_id": message.From.ID, "text": message.Text, "edited_at": message.Time.UTC().Format(time.RFC3339)})
	}
	// A message its writer changed after the agent took it up stays as it was read. One no session read is read as it stands now
	if message.Edited && !g.reworded(ctx, link, message) {
		return
	}
	// The hooks of the profile may drop or reword a message before who wrote it is let in. What was said aloud in a room is theirs once
	// it is heard
	if !message.Spoken {
		var goes bool
		if message, goes = g.dispatched(ctx, link, message); !goes {
			return
		}
	}
	decision := g.access.Admit(ctx, link.Config, admission(link, message))
	if decision.Verdict != access.Allow {
		// What someone the profile does not let in said in a room is not listened to, and nobody is told so there
		if message.Spoken {
			discard(message.Files)
			return
		}
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, "")
		}
		// What someone let in wrote without naming the bot is kept for the sessions of the chat, in the profile that answers there, where
		// a reply may call them by name from now on
		if decision.Unaddressed {
			answering := g.routed(link, message)
			g.met(ctx, answering, message.Chat, message.From)
			g.overhear(ctx, answering, message)
		}
		if reply := strings.TrimSpace(decision.Reply); reply != "" && decision.Verdict != access.Ignore {
			if err := g.reply(ctx, link, message, reply, false); err != nil {
				link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("An unapproved user could not be notified")
			}
		}
		return
	}
	// A press of a button a registrant posted is that registrant's to answer
	if g.acted(ctx, link, message) {
		return
	}
	// What was said aloud in a room becomes the text of the message, and silence becomes nothing
	if message.Spoken {
		heard, ok := g.overheard(ctx, link, message)
		if !ok {
			return
		}
		if message, ok = g.dispatched(ctx, link, heard); !ok {
			return
		}
	}
	// A command of the app's own is answered by the connection it came in on
	if g.commanded(ctx, link, message) {
		g.reached(link, nil, message.Chat, message.ID)
		return
	}
	// A chat the profile has another profile answer is handled as that profile's, through this connection
	link = g.routed(link, message)
	// Who wrote is known by name in the chat from now on, so a reply that calls them tells them where the app has mentions. Someone the
	// profile does not let in is never kept
	g.met(ctx, link, message.Chat, message.From)
	// A call of the bot by name alone takes up the voice message its writer left in the chat lately without calling it, as what they said
	if voice, ok := g.claimed(link, message); ok {
		message = voice
	}
	if err := g.converse(ctx, link, message, decision.Named, decision.Commands); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A chat message was not handled")
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, strs.Full(err.Error()))
			return
		}
		if err := g.reply(ctx, link, message, strs.Full(err.Error()), false); err != nil {
			link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Could not tell a user why their message was not handled")
		}
	}
}

// What the engine that decides who may write weighs of a message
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

// Answers the press of a button where the app waits for an answer
func (g *Gateway) acknowledge(ctx context.Context, link *Link, press Press, text string) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	if acknowledger, ok := conn.(Acknowledger); ok {
		acknowledger.Acknowledge(ctx, press, text)
	}
}

// Hands the press of a button a registrant posted to that registrant, true when one took it: a press of a button of the host's own, or of
// one no registrant answers, is left to the chat's session. What the registrant answers is told to the one who pressed alone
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
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A plugin button press was not answered")
		told = strs.Full(err.Error())
	}
	g.acknowledge(ctx, link, *message.Press, told)
	return true
}

// Readies the session of a chat a user opened without writing there yet, as their first message would, where the profile lets them in:
// the chat's session is found or made and brought up to what became of it, then followed where the agent holds it already. The agent is
// told nothing and nothing is posted: what the chat would be told of starting over waits for that first message, and the chat counts as
// used as it was opened, so its session rests from then on
func (g *Gateway) ready(ctx context.Context, link *Link, message Message) {
	if _, ok := g.agent(); !ok || !g.access.Opens(ctx, link.Config, admission(link, message)) {
		return
	}
	link = g.routed(link, message)
	g.met(ctx, link, message.Chat, message.From)
	r, err := g.route(ctx, link, message)
	if err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("An opened chat's session could not be prepared")
		return
	}
	started, err := g.settle(ctx, link, r, time.Now())
	if err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("An opened chat's session could not be refreshed")
		return
	}
	r.mu.Lock()
	r.Opened = time.Now()
	if started != "" {
		r.Started = started
	}
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A chat that was opened could not be kept")
	}
	g.followed(link, r, false)
}

// The word of a command a message starts with, in small letters, without its slash and whatever names the bot after an at sign, and the
// rest of the message after the blank space that ends the word. Empty for a message that is no command
func command(text string) (word, rest string) {
	word, rest = spelled(text)
	return strings.ToLower(word), rest
}

// The word of a command a message starts with as it was typed, without its slash and whatever names the bot after an at sign, and the
// rest of the message. Empty for a message that is no command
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

// Sends what a user wrote to the session their chat talks to, followed so the chat hears what comes of it. A word that starts the chat
// over starts it over, /stop stops the reply at once, an answer to a question of the agent goes to the question, and a session that is
// gone gives way to a new one. Named says the message named the bot or was written to it alone, so a reply is waited for, and commands
// names the commands the sender may run there where the profile limits theirs, nil for every one
func (g *Gateway) converse(ctx context.Context, link *Link, message Message, named bool, commands []string) error {
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	// A command the message carries runs knowing who wrote it, such as /pause, which says who paused icebath
	ctx = slash.WithBy(ctx, writer(link, message.From))
	chat, thread := g.threaded(ctx, link, message)
	message.Chat = chat
	r, err := g.route(ctx, link, message)
	if err != nil {
		return err
	}
	// The chat speaks what its session chose, otherwise what the profile chose, otherwise the language the app says the user who wrote uses
	ctx = g.inLanguage(ctx, link, r, message.From)
	if thread != "" {
		// A thread the host started is the host's to name, after the session once that has a title
		r.mu.Lock()
		r.Threaded, r.Titled = true, thread
		r.mu.Unlock()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A chat's thread could not be kept")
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
			"This chat starts over in a new session. The previous session is saved, and /resume returns to it.")
		return nil
	}
	// What became of the chat's session since it last wrote is settled before the message is read, and the chat is told of starting over
	// then or as it was opened before this message
	started, err := g.settle(ctx, link, r, time.Now())
	if err != nil {
		return err
	}
	// Settling may have started the chat over in a new session, whose language is the one spoken from here
	ctx = g.inLanguage(ctx, link, r, message.From)
	r.mu.Lock()
	kept := r.Started
	r.Started = ""
	r.mu.Unlock()
	if kept != "" {
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A chat's session could not be kept")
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
	// A bare yes or no answers the approval prompt that waits in the chat
	if g.spoken(ctx, link, r, agent, message) {
		return nil
	}
	if answered, err := g.answer(ctx, link, r, agent, message); answered || err != nil {
		return err
	}
	// While icebath is paused a message that is no command and answers nothing is not passed on, its chat told so once for each stop
	if word == "" && g.pausing(ctx, link, message) {
		return nil
	}
	// A hook of the profile may take over a message that is no command before the session hears of it
	if word == "" && g.consumed(ctx, link, r, message) {
		return nil
	}
	files, problems := g.take(ctx, link, message.Files)
	// The voice messages among them are turned into text, which the agent reads as what the user said
	heard := g.listen(ctx, link, message, files)
	spoke := message.Spoken || len(heard) > 0
	said := Said{Text: wording(message, files, problems, heard, g.shown(link.Config), true), ID: message.ID, Files: files, Known: answers(link.Config),
		Commands: commands, Grace: link.Config.GetDuration(gatewayconfig.FollowupGrace), Spoken: spoke, Cut: message.Cut, Waits: message.Waits,
		Platform: link.Platform.Name, From: message.From, ChatType: cmp.Or(message.Chat.Kind, Direct)}
	if word != "" {
		// A command reaches the agent with the command first, the way the commands of the server are found: without what the message
		// answers before it, and without the name of the bot some apps write after the word in a chat of several people. The files it
		// carried follow it
		typed := message
		typed.Reply, typed.Text = nil, strings.TrimSpace("/"+word+" "+rest)
		said.Text = wording(typed, files, problems, heard, g.shown(link.Config), true)
	}
	if strings.TrimSpace(said.Text) == "" {
		return nil
	}
	// A command is always answered, as is whatever names the bot, unless the rules of the chat let any message go without a reply
	named = named || word != ""
	// In a chat of several people the session is shown what else was said there, above anything but a command, which is sent as it is
	if word == "" {
		// The words typed alone and the message as its writer wrote it stay apart from what the chat puts above them for the agent
		said.Typed = strings.TrimSpace(message.Text)
		written := said.Text
		if context := g.recall(ctx, link, r, message, worth(message, files, problems, heard, g.shown(link.Config))); context != "" {
			said.Text = context + "\n\n" + said.Text
		}
		// The session is told of the room the bot talks in for the chat whenever that changed
		if room := g.roomed(ctx, link, r); room != "" {
			said.Text = room + "\n\n" + said.Text
		}
		if said.Text != written {
			said.Written = written
		}
	}
	// The answer to a command that came the way of the app that answers the one who wrote alone goes back that way
	r.mu.Lock()
	r.private = ""
	if message.Private && word != "" {
		r.private = message.ID
	}
	r.mu.Unlock()
	// The reply never sends back what the message carried for naming it bare
	g.answering(ctx, link, r, files)
	session := g.asked(ctx, link, r, agent, message.ID, named, spoke)
	g.followed(link, r, true)
	// The turn runs in the session asked for, and speaks its language
	ctx = g.inLanguage(ctx, link, r, message.From)
	// A chat grown too long is shortened before the agent answers a message there, which waits for that no longer than the profile lets
	// it. A command is answered at once
	if word == "" {
		g.shorten(ctx, link, r, agent, session)
	}
	// A session that moved to another profile while the message was read is no chat's of this profile any more, so the message goes to
	// the session the chat finds in its own profile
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
		// The session was deleted since the chat last wrote, so the chat goes on in a new one
		if _, err = g.renew(ctx, link, r, session, sessions.EndReset); err != nil {
			return err
		}
		session = g.asked(ctx, link, r, agent, message.ID, named, spoke)
		g.followed(link, r, true)
		ctx = g.inLanguage(ctx, link, r, message.From)
		err = agent.Send(ctx, session, said)
	}
	// A command gets no mark: most are answered at once, with no reply whose end would take the mark off again
	if err == nil && word == "" {
		g.working(ctx, link, r, message.ID)
	}
	return err
}

// Emoji a message is marked with while the agent works on it, once its reply ended, and once its reply failed
const (
	markWorking = "👀"
	markDone    = "✅"
	markFailed  = "❌"
)

// Marks the user's message as being worked on, where the profile asks for it and the app marks messages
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

// Marks the message the agent worked on as done, its reply having ended
func (g *Gateway) finished(ctx context.Context, link *Link, r *route) {
	r.mu.Lock()
	message := r.marked
	r.marked = ""
	r.mu.Unlock()
	conn, err := link.connection()
	if err != nil {
		return
	}
	// An app that waits for a whole reply hears that the agent has nothing more to write there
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

// Marks the message the agent worked on as failed, its reply having failed, so the end of the reply marks it no more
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

// wording returns what the agent is sent for a message: its writer in a group chat, the message it answers, the text, and the saved
// location of each attached file, with a line for each file left out. At gives the path the agent's commands see for a local file. Read
// sends a small text file's contents with it, so the agent need not open it.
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
		// A voice message is read as what it says, as far as that was heard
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
		// A file is told by the name the user gave it, which says what it is
		if file.Kind == Document && strings.TrimSpace(file.Name) != "" {
			line = fmt.Sprintf("[The user sent the file %s, kept at %s", strs.Line(file.Name), at(file.Path))
		}
		// A small file of text is told with what it says, after whatever the user wrote beside it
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
