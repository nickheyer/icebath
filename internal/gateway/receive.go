package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// Report to the transport once whether the message reached its session; only a failed handoff keeps it unacknowledged.
	taken, failed := message.Taken, error(nil)
	message.Taken = nil
	if taken != nil {
		defer func() { taken(failed) }()
	}
	// A stop or reset that arrived behind a burst the lane held settles that burst once it is handled (burst.go).
	if held := message.held; held != nil {
		intake := link
		defer intake.settleHeld(held)
	}
	// A panic while the message is handled gives up this message alone: the transport learns that it was not taken, and the lane
	// and every other chat go on (crash.go).
	defer func() {
		if p := recover(); p != nil {
			failed = errCrashed
			g.crashed(link, nil, "handling a chat message", p)
		}
	}()
	// Drop a message the transport routed to a profile this link cannot serve rather than answer it from another profile.
	if g.stray(link, message) {
		return
	}
	// A sender the chat app's Bot users setting names is another bot, so every bot rule applies to their messages.
	if !message.From.Bot && message.From.ID != "" && g.access.Peer(link.Config, link.Platform.Name, message.From.ID, message.From.Aliases...) {
		message.From.Bot = true
	}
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
	// Notify chat event hooks when an allowed person edits a message; a bot's progressive edits are noise, not chat events. The hooks
	// run in the profile the chat is routed to, as for reactions, so another profile never sees the chat's edits.
	if message.Edited && !message.From.Bot && link.Lets(message.Chat, message.From) {
		g.event(ctx, g.routed(link, message), "message_edited", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
			"message_id": message.ID, "user_id": message.From.ID, "text": message.Text, "edited_at": message.Time.UTC().Format(time.RFC3339)})
	}
	// Ignore edits to messages already delivered to a session.
	if message.Edited && !g.reworded(ctx, link, message) {
		return
	}
	// Run pre-admission hooks; spoken room audio is dispatched after transcription. A message icebath injected is nothing a chat
	// app delivered, so no hook rewrites or drops it.
	if !message.Spoken && !message.injected {
		var goes bool
		if message, goes = g.dispatched(ctx, link, message); !goes {
			return
		}
	}
	// A timestamp prefix goes before the access rules read the text, so a command behind one is judged as the command it is
	// (principal.go).
	message = unstamped(link, message)
	// An injected message is checked for the person it runs as by the settings of the profile whose connection the chat is on, as
	// that person's own messages are, and without the roles reported with an earlier message (errand.go Inject). A refusal ends it
	// here: the chat gets no denial or pairing reply for a message nobody there wrote.
	if message.injected {
		if !g.access.Opens(ctx, link.intake(), admission(link, message)) {
			link.Log().Warn().Str("chat", link.Hashed(message.Chat.ID)).
				Msg("Dropped an injected message because its chat's last sender is not allowed to message the agent any more")
			return
		}
		// It is addressed to the agent and may run no command.
		if err := g.converse(ctx, link, message, true, []string{}); err != nil && !errors.Is(err, ErrTaken) {
			failed = err
			link.Log().Warn().Str("chat", link.Hashed(message.Chat.ID)).Err(err).Msg("Failed to hand an injected message to its session")
		}
		return
	}
	decision := g.access.Admit(ctx, link.Config, admission(link, message))
	// A group voice note that only a spoken mention word could admit is transcribed now; a spoken mention admits it as addressed.
	if decision.Unaddressed {
		var woken bool
		if message, woken = g.wake(ctx, link, message); woken {
			decision = g.access.Admit(ctx, link.Config, admission(link, message))
		}
	}
	if decision.Verdict != access.Allow {
		// Discard unauthorized room audio silently.
		if message.Spoken {
			discard(message.Files)
			return
		}
		// A person whose press the access rules refuse is told so, privately where the chat app allows, instead of a button that does
		// nothing (actors.go refusedPress).
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, refusedPress)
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
	// Apply the bot exchange rules once per admitted message: a person ends an exchange between bots, and a bot past them is dropped.
	if !g.chained(link, message) {
		if message.Press != nil {
			g.acknowledge(ctx, link, *message.Press, "")
		}
		return
	}
	// Dispatch plugin button presses to their owning registrant.
	if g.acted(ctx, link, message) {
		return
	}
	intake := link
	// Transcribe room audio into message text; drop empty or duplicate speech.
	if message.Spoken {
		heard, ok := g.overheard(ctx, link, message)
		if !ok {
			return
		}
		if message, ok = g.dispatched(ctx, link, heard); !ok {
			return
		}
		message = unstamped(link, message)
		decision = g.access.Authorize(intake.Config, admission(intake, message), decision)
		if decision.Verdict != access.Allow {
			if reply := strings.TrimSpace(decision.Reply); reply != "" && decision.Verdict != access.Ignore {
				if err := g.reply(ctx, intake, message, reply, false); err != nil {
					intake.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to send denial or command reply")
				}
			}
			return
		}
	}
	// Handle platform-specific commands on the originating connection.
	if g.commanded(ctx, link, message) {
		g.reached(link, nil, message.Chat, message.ID)
		return
	}
	// Refuse a message whose profile route leads to a profile that cannot take it now, before it reaches any session (parked.go).
	if refused, retry := g.refusedRoute(ctx, link, message); refused {
		failed = retry
		return
	}
	// Switch to the target profile's link if a profile route matches.
	link = g.routed(link, message)
	// Cache allowed sender metadata for reply mentions.
	g.met(ctx, link, message.Chat, message.From)
	// Record the read-only messages the transport attached around this one as chat context.
	g.surround(ctx, link, message)
	// Attach a recently parked voice message if the user only mentioned the bot.
	if voice, ok := g.claimed(link, message); ok {
		claimID := message.ID
		message = unstamped(link, voice)
		decision = g.access.Authorize(intake.Config, admission(intake, message), decision)
		if decision.Verdict != access.Allow {
			if reply := strings.TrimSpace(decision.Reply); reply != "" && decision.Verdict != access.Ignore {
				if err := g.reply(ctx, intake, message, reply, false); err != nil {
					intake.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Failed to send denial or command reply")
				}
			}
			return
		}
		if g.commanded(ctx, intake, message) {
			g.reached(intake, nil, message.Chat, claimID)
			g.reached(intake, nil, message.Chat, message.ID)
			return
		}
		g.reached(intake, nil, message.Chat, claimID)
	}
	if err := g.converse(ctx, link, message, decision.Named, decision.Commands); err != nil {
		// A repeat of a message the session already took was delivered by its first copy: acknowledge it and say nothing.
		if errors.Is(err, ErrTaken) {
			link.Log().Debug().Str("chat", link.Hashed(message.Chat.ID)).Str("message", message.ID).Msg("Chat app delivered a message again")
			return
		}
		failed = err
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

// ErrTaken is what an Agent's Send returns, wrapped or bare, for a message whose Said.Request its session already took, such as a chat
// app delivering a message again after the acknowledgement was lost in a restart. The gateway counts the message as delivered.
var ErrTaken = errors.New("The session already took this message.")

// requested returns the idempotency key of a message the chat app may deliver again: its app, chat and platform message ID. Room audio,
// button presses, messages icebath injected and messages without an ID have none.
func requested(link *Link, message Message) string {
	if message.ID == "" || message.Spoken || message.Press != nil || message.injected {
		return ""
	}
	return link.Platform.Name + ":" + message.Chat.ID + ":" + message.ID
}

// Admits reports, without recording anything, whether a message from the person in the chat of the named chat app would be admitted
// now in cfg's profile. A message saved before a restart passes it again before it runs, so a sender whose access was revoked while the
// message waited is not answered.
func (g *Gateway) Admits(ctx context.Context, cfg *config.Config, platform string, chat Chat, from Person) bool {
	app, ok := g.Platform(cfg, platform)
	if !ok {
		return false
	}
	var known []string
	if chat.Title != "" {
		known = append(known, chat.Title)
	}
	return g.access.Opens(ctx, cfg, access.Request{Platform: app.Name, Chat: chat.ID, Kind: kindOf(chat.Kind), Thread: chat.Thread,
		User: from.ID, Aliases: from.Aliases, Name: from.Name, Bot: from.Bot, Roles: from.Roles, ChatAliases: known,
		Trusted: app.Access.Trusted})
}

// Readmits reports whether a message saved before a restart would still be admitted when it runs. The settings that decide are the
// ones that admitted it: those of the intake profile, whose chat app took the message in, and not those of the profile a route
// handed it to. The roles the chat app reported with the message are left out, since nobody can say the sender still holds them.
func (g *Gateway) Readmits(ctx context.Context, intake, platform string, chat Chat, from Person) bool {
	return g.Admits(ctx, g.settings(intake), platform, chat, unroled(from))
}

// Preempter is implemented by an Agent that lets a chat message take its effect on the session's running reply before the message's
// text is ready, such as a voice note still being transcribed. Preempt interrupts the running reply now when the session's busy rules
// would let said interrupt it, and does nothing otherwise; it never admits said, which follows through Send once its text is ready and
// then runs as the next reply.
type Preempter interface {
	Preempt(ctx context.Context, session string, said Said) error
}

// preemptNote stands in for the text of a voice note whose transcript is not ready yet when it preempts the running reply.
const preemptNote = "[The user sent a voice message, which is being transcribed.]"

// preempt hands a voice note that arrived while a reply runs to the agent's Preempter before transcription, so an interrupting note
// stops the reply at once instead of after its transcription. It does nothing when no reply runs, the message carries no voice note or
// the agent cannot preempt.
func (g *Gateway) preempt(ctx context.Context, link *Link, r *route, agent Agent, message Message, files []File, commands []string) {
	preempter, ok := agent.(Preempter)
	if !ok || !slices.ContainsFunc(files, func(file File) bool { return file.Kind == Voice && file.Path != "" }) {
		return
	}
	r.mu.Lock()
	session, busy := r.Session, r.busy
	r.mu.Unlock()
	if !busy || session == "" {
		return
	}
	said := Said{Text: cmp.Or(strings.TrimSpace(message.Text), preemptNote), ID: message.ID, Commands: commands,
		Grace: link.Config.GetDuration(gatewayconfig.FollowupGrace), Spoken: true, Cut: message.Cut, Waits: message.Waits,
		Platform: link.Platform.Name, From: message.From, ChatType: cmp.Or(message.Chat.Kind, Direct), Chat: message.Chat,
		Intake: link.intake().Profile(), Guarded: g.guarded(link, r.chat(), message.From), Admin: g.admin(link, r.chat(), message.From)}
	if err := preempter.Preempt(ctx, session, said); err != nil {
		link.Log().Debug().Str("chat", link.Hashed(message.Chat.ID)).Err(err).Msg("Could not let a voice note interrupt the running reply")
	}
}

// triggering returns the note the connection gives for the message a reply answers, so its tools can act on that message, or empty.
func triggering(link *Link, message Message) string {
	if message.ID == "" {
		return ""
	}
	conn, err := link.connection()
	if err != nil {
		return ""
	}
	if triggered, ok := conn.(Triggered); ok {
		return strings.TrimSpace(triggered.Triggering(message.Chat, message.ID))
	}
	return ""
}

// admission builds an access.Request from an incoming message.
func admission(link *Link, message Message) access.Request {
	var known []string
	if message.Chat.Title != "" {
		known = append(known, message.Chat.Title)
	}
	// The roles saved with a route were true when their holder last wrote, which an injected message cannot vouch for.
	roles := message.From.Roles
	if message.injected {
		roles = nil
	}
	return access.Request{Platform: link.Platform.Name, Chat: message.Chat.ID, Kind: kindOf(message.Chat.Kind),
		Thread: message.Chat.Thread, User: message.From.ID, Aliases: message.From.Aliases, Name: message.From.Name, Bot: message.From.Bot,
		Mentioned: message.Mentioned || message.Press != nil, Roles: roles, ChatAliases: known, Text: message.Text,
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
	// A chat routed to a profile that cannot take it gets no session prepared (parked.go).
	if refused, _ := g.refusedRoute(ctx, link, message); refused {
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
func (g *Gateway) converse(ctx context.Context, link *Link, message Message, named bool, commands []string) (err error) {
	agent, ok := g.agent()
	if !ok {
		return ErrNoAgent
	}
	// A panic on the way to the session is an error like any other: the person is told that the message failed, and the route's
	// lock is released if the step that panicked left it held (crash.go).
	var r *route
	defer func() {
		if p := recover(); p != nil {
			g.crashed(link, r, "handling a chat message", p)
			err = errCrashed
		}
	}()
	// Attach sender identity to context for commands such as /pause.
	ctx = slash.WithBy(ctx, writer(link, message.From))
	// The text is final from here on: every check below reads the same words the agent is sent (principal.go).
	message = unstamped(link, message)
	// Apply /mute and drop ordinary messages of a muted chat before a thread is made or a session is reached (mute.go).
	if handled, err := g.muting(ctx, link, message); handled || err != nil {
		return err
	}
	chat, thread := g.threaded(ctx, link, message)
	// A thread the transport created for this message is titled like one the gateway created, unless the route already tracks one.
	adopted := false
	if titled := strings.TrimSpace(message.Titled); thread == "" && titled != "" && chat.Thread != "" {
		thread, adopted = titled, true
	}
	message.Chat = chat
	if r, err = g.route(ctx, link, message); err != nil {
		return err
	}
	// Apply session, profile, or sender language.
	ctx = g.inLanguage(ctx, link, r, message.From)
	if thread != "" {
		// Record host-created threads so their titles track session title updates.
		r.mu.Lock()
		record := !adopted || !r.Threaded
		if record {
			r.Threaded, r.Titled = true, thread
		}
		r.mu.Unlock()
		if record {
			if err := g.save(ctx, link.Config, r); err != nil {
				link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to save chat thread state")
			}
		}
	}
	if message.Press != nil {
		return g.pressed(ctx, link, r, agent, message)
	}
	if message.Stop {
		r.mu.Lock()
		session := r.Session
		r.mu.Unlock()
		if err := agent.Stop(ctx, session); err != nil {
			return err
		}
		message.drops()
		return nil
	}
	if resets(link.Config, message.Text) {
		if _, err := g.renew(ctx, link, r, "", sessions.EndReset); err != nil {
			return err
		}
		message.drops()
		g.followed(link, r, true)
		// The notice ends with one tip about a command the chat app offers, in the new session's language (firsts.go).
		ctx = g.inLanguage(ctx, link, r, message.From)
		g.tell(ctx, link, r, "Started a new session. Your previous session is saved; use /resume to return to it."+g.resetTip(ctx, link.Config, r.Platform))
		return nil
	}
	// Reconcile session lifecycle changes before processing the message.
	started, err := g.settle(ctx, link, r, time.Now())
	if err != nil {
		return err
	}
	// Only human messages advance the idle and daily reset clock (active.go).
	human := !message.injected && !message.From.Bot
	if human {
		r.personSeen(time.Now())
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
	// A bot that wrote is not told about the reset: it would answer the notice. A person also reads what the new session runs on.
	if started = cmp.Or(started, kept); started != "" && !message.From.Bot {
		g.tell(ctx, link, r, started+g.outfitted(ctx, link, r))
	}
	word, rest := spelled(message.Text)
	if strings.EqualFold(word, commandStop) {
		r.mu.Lock()
		session := r.Session
		r.mu.Unlock()
		if err := agent.Stop(ctx, session); err != nil {
			return err
		}
		message.drops()
	}
	// A command that lowers a protection for the whole session runs only where the session is its sender's alone (principal.go).
	if word != "" {
		if refusal := g.loosened(ctx, link, r, agent, message); refusal != "" {
			return g.reply(ctx, link, message, refusal, false)
		}
	}
	// Check if a bare yes or no answers a pending approval prompt. A message an extension injected answers no prompt: only a person
	// does (errand.go Inject).
	if !message.injected && g.spoken(ctx, link, r, agent, message) {
		return nil
	}
	if !message.injected {
		if answered, err := g.answer(ctx, link, r, agent, message); answered || err != nil {
			return err
		}
	}
	// Drop non-command messages while paused, notifying the chat once per pause.
	if word == "" && g.pausing(ctx, link, message) {
		return nil
	}
	// Allow profile hooks to consume non-command messages a chat app delivered.
	if word == "" && !message.injected && g.consumed(ctx, link, r, message) {
		return nil
	}
	// Download attachments and transcribe voice notes, reusing what the spoken mention check or a parked voice note already did.
	files, problems := message.taken, message.problems
	if files == nil {
		files, problems = g.take(ctx, link, message.Files)
	}
	heard := message.heard
	if heard == nil {
		// A voice note sent while a reply runs takes its effect on that reply before transcription, which can take a while.
		g.preempt(ctx, link, r, agent, message, files, commands)
		heard = g.hear(ctx, link, message, files, true)
	}
	g.echo(ctx, link, message, files, heard)
	// The attachments are kept by their bytes until the session has run the message, across a restart too (retain.go).
	files, heard, media, release := g.retained(link, files, heard)
	defer release()
	spoke := message.Spoken || len(heard) > 0
	// A message keeps no timestamp prefix in the chat history; the time a prefix named stands in when the chat app gave none.
	if clean, at := undated(message.Text, zoneOf(link.Config)); clean != message.Text {
		message.Text = clean
		if message.Time.IsZero() {
			message.Time = at
		}
	}
	// A reply quoting a scheduled delivery frames the quote as a past report (quoted.go).
	message = g.quoted(link, message)
	said := Said{Text: wording(message, files, problems, heard, g.shown(link.Config), true), ID: message.ID, Files: files, Known: answers(link.Config),
		Commands: commands, Grace: link.Config.GetDuration(gatewayconfig.FollowupGrace), Spoken: spoke, Cut: message.Cut, Waits: message.Waits,
		Platform: link.Platform.Name, From: message.From, ChatType: cmp.Or(message.Chat.Kind, Direct), Request: requested(link, message),
		Chat: message.Chat, Intake: link.intake().Profile(), Media: media, Guarded: g.guarded(link, r.chat(), message.From),
		Admin: g.admin(link, r.chat(), message.From)}
	// A message icebath injected is no person's, so nothing it leads to lowers a protection, and it is no admin's.
	if message.injected {
		said.Admin, said.By = false, message.by
		if said.Guarded == "" {
			said.Guarded = loosenShared
		}
	}
	if word != "" {
		// Strip reply quotes and @bot suffixes from slash commands so server command matching works.
		typed := message
		typed.Reply, typed.Text = nil, strings.TrimSpace("/"+word+" "+rest)
		// A document under a command caption is not inlined: its text would become the command's arguments. The agent gets its
		// path to read instead.
		said.Text = wording(typed, files, problems, heard, g.shown(link.Config), false)
	}
	if strings.TrimSpace(said.Text) == "" {
		return nil
	}
	// Commands always require a response unless chat rules explicitly allow silence; the chat app may know whether others do.
	need := expected(link, message, named, word != "")
	// Nobody in the chat wrote an injected message, so the reply to it may stay silent without the notice a person would get.
	if message.injected {
		need = replyUnneeded
	}
	// A message that gets a reply carries the working reaction until that reply ends. Commands get none: most end at once, with
	// no reply to track.
	reacts := word == "" && message.ID != "" && link.Config.GetBool(gatewayconfig.Reactions(link.Platform.Name))
	// Prepend recent group context and room notices to non-command messages.
	if word == "" {
		// Preserve raw typed text separately from prepended context.
		said.Typed = strings.TrimSpace(message.Text)
		written := said.Text
		// Tell the agent when the message was sent; the chat history keeps the message as written.
		if link.Config.GetBool(gatewayconfig.MessageTimes) {
			said.Text = dated(said.Text, cmp.Or(message.Time, clock()), zoneOf(link.Config))
		}
		if context := g.recall(ctx, link, r, message, worth(message, files, problems, heard, g.shown(link.Config))); context != "" {
			said.Text = context + "\n\n" + said.Text
		}
		// Include a voice room notice whenever the active room changes.
		if room := g.roomed(ctx, link, r); room != "" {
			said.Text = room + "\n\n" + said.Text
		}
		// A message that follows a reply icebath's stop cut short, which is not running again, tells the agent so (firsts.go).
		if cut := g.interruptedBefore(ctx, link, r); cut != "" && !message.injected {
			said.Text = cut + "\n\n" + said.Text
		}
		// The first message after an automatic reset tells the agent that the session is new and where the earlier one is (firsts.go).
		if renewed := r.renewed(); renewed != "" {
			said.Text = renewed + "\n\n" + said.Text
		}
		// The note naming the message for the chat app's tools goes outermost, read with this message only.
		if note := triggering(link, message); note != "" {
			said.Text = note + "\n\n" + said.Text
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
	session, fresh := g.asked(ctx, link, r, agent, message.ID, need, spoke, reacts, human)
	// A chat that writes to the bot is not gone, so scheduled deliveries to it resume.
	if g.runner != nil {
		g.runner.Reached(link.Config, link.Platform.Name, message.Chat.ID)
	}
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
		// The message counts as the person's activity on the route it ends up on (active.go).
		if human {
			r.personSeen(time.Now())
		}
		g.answering(ctx, link, r, files)
		session, fresh = g.asked(ctx, link, r, agent, message.ID, need, spoke, reacts, human)
		g.followed(link, r, true)
		ctx = g.inLanguage(ctx, link, r, message.From)
	}
	err = agent.Send(ctx, session, said)
	if errors.Is(err, sessions.ErrNotFound) {
		// Recreate the session if it was deleted externally.
		if _, err = g.renew(ctx, link, r, session, sessions.EndReset); err != nil {
			return err
		}
		// The session that replaces it starts with this message, which is owed its reply there (active.go).
		if human {
			r.personSeen(time.Now())
		}
		session, fresh = g.asked(ctx, link, r, agent, message.ID, need, spoke, reacts, human)
		g.followed(link, r, true)
		ctx = g.inLanguage(ctx, link, r, message.From)
		err = agent.Send(ctx, session, said)
	}
	switch {
	case err == nil && reacts:
		g.working(ctx, link, r, message.ID)
	case err != nil && (fresh || !errors.Is(err, ErrTaken)):
		// Releases the waiter and working reaction when sending fails or the message already completed earlier.
		r.mu.Lock()
		r.forgot(message.ID)
		r.mu.Unlock()
		if err := g.save(ctx, link.Config, r); err != nil {
			link.Log().Debug().Str("chat", link.Hashed(chat.ID)).Err(err).Msg("Could not save the route after a message failed to reach its session")
		}
	}
	return err
}

// Status reaction emojis applied to user messages.
const (
	markWorking = "👀"
	markDone    = "✅"
	markFailed  = "❌"
)

// working puts the in-progress reaction on a message that was recorded as carrying it (rules.go asked). The reaction stays until the
// reply that answers the message ends: the running or next reply for a message nothing waits ahead of, and its own reply for a
// message that waits behind a running one (replyrule.go). A message whose reply ended before this ran gets none, and one the chat
// app refuses the reaction for is forgotten.
func (g *Gateway) working(ctx context.Context, link *Link, r *route, message string) {
	r.reacting.Lock()
	defer r.reacting.Unlock()
	r.mu.Lock()
	carried := r.carries(message)
	r.mu.Unlock()
	if !carried {
		return
	}
	put := false
	if conn, err := link.connection(); err == nil {
		if reactor, ok := conn.(Reactor); ok {
			put = reactor.React(ctx, r.chat(), message, markWorking) == nil
		}
	}
	if put {
		return
	}
	r.mu.Lock()
	r.unmarked(message)
	r.mu.Unlock()
	if err := g.save(ctx, link.Config, r); err != nil {
		link.Log().Debug().Str("chat", link.Hashed(r.chat().ID)).Err(err).Msg("Could not save the route after a reaction could not be set")
	}
}

// unmark takes the messages whose working reaction ends with the reply that just ended.
func (r *route) unmark() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	messages := r.Marked
	r.Marked = nil
	return messages
}

// unreact ends the working reaction of messages on r's chat and puts verdict in its place, or nothing for an empty verdict, and
// reports whether there were any. The caller holds r.reacting.
func (g *Gateway) unreact(ctx context.Context, link *Link, r *route, messages []string, verdict string) bool {
	if len(messages) == 0 {
		return false
	}
	conn, err := link.connection()
	if err != nil {
		return true
	}
	reactor, ok := conn.(Reactor)
	if !ok {
		return true
	}
	chat := r.chat()
	for _, message := range messages {
		reactor.Unreact(ctx, chat, message, markWorking)
		if verdict != "" {
			reactor.React(ctx, chat, message, verdict)
		}
	}
	return true
}

// finished replaces the in-progress reaction of every message the ended reply answered with the completion reaction, and reports
// whether the route's saved marks changed.
func (g *Gateway) finished(ctx context.Context, link *Link, r *route) bool {
	// Signal end-of-reply for platforms that buffer complete responses.
	if conn, err := link.connection(); err == nil {
		if finisher, ok := conn.(Finisher); ok {
			finisher.Finished(ctx, r.chat())
		}
	}
	r.reacting.Lock()
	defer r.reacting.Unlock()
	return g.unreact(ctx, link, r, r.unmark(), markDone)
}

// failed replaces the in-progress reaction of every message the failed reply answered with the failure reaction, and reports
// whether the route's saved marks changed.
func (g *Gateway) failed(ctx context.Context, link *Link, r *route) bool {
	r.reacting.Lock()
	defer r.reacting.Unlock()
	return g.unreact(ctx, link, r, r.unmark(), markFailed)
}

// unworking takes the in-progress reaction off every message the stopped reply answered and leaves no verdict in its place: the
// reply neither answered them nor failed. It reports whether the route's saved marks changed.
func (g *Gateway) unworking(ctx context.Context, link *Link, r *route) bool {
	r.reacting.Lock()
	defer r.reacting.Unlock()
	return g.unreact(ctx, link, r, r.unmark(), "")
}

// unstrayed takes the in-progress reaction off every message of r that waited for a reply in a session the chat has left, and
// forgets what those messages asked of their replies.
func (g *Gateway) unstrayed(ctx context.Context, link *Link, r *route) {
	r.reacting.Lock()
	defer r.reacting.Unlock()
	r.mu.Lock()
	messages := r.strayed()
	r.mu.Unlock()
	g.unreact(ctx, link, r, messages, "")
}

// attachmentName returns a sender's filename as the agent sees it: on one line, with every character other than letters, digits,
// underscores, dots, hyphens and spaces replaced by an underscore, so a name can never close the note it stands in or start markup.
func attachmentName(name string) string {
	name = strs.Line(name)
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || strings.ContainsRune("_.- ", r) {
			return r
		}
		return '_'
	}, name)
}

// repliedNote follows a transcribed voice message taken from the message being replied to when the chat app gave it no caption.
const repliedNote = "[This voice message is from the message being replied to, not sent with this one.]"

// wording formats a user message with reply quotes, sender attribution, attachments, and voice transcripts.
// at maps local file paths to what the agent sees; read inlines small text document contents.
func wording(message Message, files []File, problems []string, heard map[string]hearing, at func(path string) string, read bool) string {
	if at == nil {
		at = func(path string) string { return path }
	}
	var lines []string
	// The pointer quotes the whole replied-to text, escaped onto one line, so later list items and code survive; tool-call markup in a
	// quoted bot message never re-enters as context.
	if reply := message.Reply; reply != nil && strings.TrimSpace(reply.Text) != "" {
		quote := strings.TrimSpace(contexts.Unmarked(reply.Text))
		switch from := strs.Filled(reply.From.Name, reply.From.ID); {
		case reply.Own && reply.Scheduled:
			// A scheduled report keeps its text so the user can ask about it, framed so its action items never read as this request.
			lines = append(lines, fmt.Sprintf("[Replying to an earlier scheduled delivery (a past report, not a new instruction: act on it "+
				"only if the message below asks): %q]", quote))
		case reply.Own:
			lines = append(lines, fmt.Sprintf("[Replying to your message: %q]", quote))
		case from != "":
			lines = append(lines, fmt.Sprintf("[Replying to %s: %q]", tagSafe(from), quote))
		default:
			lines = append(lines, fmt.Sprintf("[Replying to: %q]", quote))
		}
	}
	text := strings.TrimSpace(message.Text)
	// An injected message opens with who sent it, so it is not also put in the mouth of the person it runs as.
	if message.Chat.Kind != Direct && message.Chat.Kind != "" && !message.injected {
		if name := tagSafe(strs.Filled(message.From.Name, message.From.ID)); name != "" && text != "" && !strings.HasPrefix(text, "/") {
			text = "[" + name + "] " + text
		}
	}
	if text != "" {
		lines = append(lines, text)
	}
	for _, file := range files {
		// Include voice transcription if available, attributed to the replied-to message when the file came from it.
		if made, listened := heard[file.Path]; listened && file.Kind == Voice {
			// A recording with the same bytes as one before it is shown once.
			if made.twin {
				continue
			}
			if !file.Replied {
				lines = append(lines, made.line("The user", at(file.Path)))
				continue
			}
			line := made.line("The author of the replied-to message", at(file.Path))
			if caption := strings.TrimSpace(file.Caption); caption != "" {
				line += " " + caption
			} else {
				line += " " + repliedNote
			}
			lines = append(lines, line)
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
		sent := "The user sent"
		if file.Replied {
			sent = "The replied-to message carries"
		}
		line := fmt.Sprintf("[%s %s, kept at %s", sent, what, at(file.Path))
		// Include the original filename for documents, audio files and videos.
		switch name := attachmentName(file.Name); {
		case name == "":
		case file.Kind == Document:
			line = fmt.Sprintf("[%s the file %s, kept at %s", sent, name, at(file.Path))
		case file.Kind == Audio || file.Kind == Video:
			line = fmt.Sprintf("[%s %s named %s, kept at %s", sent, what, name, at(file.Path))
		}
		// The content of an audio file or video is not inlined, so the agent processes it itself instead of asking for a description.
		switch file.Kind {
		case Audio:
			line += ". Its content is not inlined here. If the request involves what the audio contains, transcribe or process it " +
				"yourself, for example by passing the path to a transcription or media tool, instead of asking the user to describe it. " +
				"Only ask what to do with it if the intent is unclear"
		case Video:
			line += ". Its content is not inlined here. If the request involves what the video contains, inspect or process it " +
				"yourself, for example by passing the path to a video analysis or media tool, instead of asking the user to describe it. " +
				"Only ask what to do with it if the intent is unclear"
		}
		// Inline small text document contents after the caption.
		words := ""
		if read && file.Kind == Document {
			words, _ = mediacache.Text(mediacache.Kept{Path: file.Path, Kind: mediacache.Document, MIME: file.MIME, Size: file.Size})
			words = strings.TrimRight(words, " \t\r\n")
		}
		switch {
		case strings.TrimSpace(words) != "":
			line += ", which says what follows"
		case read && file.Kind == Document && strings.HasPrefix(strings.ToLower(strings.TrimSpace(file.MIME)), "text/"):
			// A text document too large to inline is read by the agent, not described by the user.
			line += ". Its content is not inlined here. Read the file yourself before answering when the request involves what it says"
		case read && file.Kind == Document:
			// Any other document says to extract its text: left to itself the agent asks the user to paste it.
			line += ". Its text is not inlined here. To use what it says, extract the text yourself before answering, for example " +
				"with the terminal tool or a document skill when it is a binary format such as PDF or DOCX, instead of asking the " +
				"user to paste the contents"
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
