package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often icebath checks again whether the commands in an app command menu changed
const menuEvery = time.Minute

// The mark after an emoji that asks for its coloured form, which a reaction may carry or not
var selector = string(rune(0xFE0F))

// The author the store keeps a person's reactions under, the one the agent reads them by when it tells them with the next user turn
const reactionAuthor = "user"

// Passes chat app event hooks an app event besides the messages people write, for example a reaction or an edited message. It runs in
// the background so no hook holds up the chat
func (g *Gateway) event(ctx context.Context, link *Link, kind string, payload map[string]any) {
	if g.hooks == nil || !g.hooks.Has(link.Config, hooks.GatewayPlatformEvent) {
		return
	}
	event := hooks.PlatformEvent{Platform: link.Platform.Name, Kind: kind, Payload: payload}
	g.background(func() { g.hooks.Fire(context.WithoutCancel(ctx), link.Config, event) })
}

// Notifies the hooks for each profile this icebath runs that its chat apps are starting, with the list of apps the profile has turned
// on and set up. It runs in the background so no hook holds the connections up
func (g *Gateway) started(ctx context.Context) {
	if g.hooks == nil {
		return
	}
	for _, profile := range g.runner.Scheduled() {
		cfg := g.settings(profile)
		if !g.hooks.Has(cfg, hooks.GatewayStartup) {
			continue
		}
		names := []string{}
		for _, platform := range g.Platforms(cfg) {
			if Wanted(cfg, platform) {
				names = append(names, platform.Name)
			}
		}
		event := hooks.GatewayStarted{Platforms: names, Profile: cfg.Profile()}
		g.background(func() { g.hooks.Fire(context.WithoutCancel(ctx), cfg, event) })
	}
}

// Handles a reaction someone added to a message or removed from it, when the profile admits the user in that chat. The bot ignores
// reactions it added itself, for example under a prompt. Chat app event hooks receive the reaction. A reaction on an approval prompt
// waiting for the user answers the prompt when the emoji matches one of its answers, and a reaction on a waiting question answers it when
// the emoji is a choice keycap. Any other emoji there gets a notice that it answers nothing
func (g *Gateway) reacted(ctx context.Context, link *Link, message Message) {
	reaction := message.Reaction
	if link.self(message.From) || !link.Lets(message.Chat, message.From) {
		return
	}
	g.event(ctx, link, "reaction", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
		"message_id": reaction.Message, "user_id": message.From.ID, "emojis": []string{reaction.Emoji}, "removed": reaction.Removed})
	agent, ok := g.agent()
	if !ok {
		return
	}
	key := g.key(link, message.Chat, message.From)
	g.mu.Lock()
	r := g.routes[key]
	g.mu.Unlock()
	if r == nil {
		return
	}
	choice, answers := reactionAnswers[strings.ReplaceAll(reaction.Emoji, selector, "")]
	place, keyed := keycapOf(reaction.Emoji)
	r.mu.Lock()
	id, session, prompt := "", r.Session, false
	var emojis []string
	for waiting, shown := range r.prompts {
		if shown.message != reaction.Message || !r.prompted[waiting] {
			continue
		}
		prompt = true
		// The emoji named are those the bot set under the prompt, which the app took
		emojis = append(emojis, shown.seeded...)
		for _, known := range shown.choices {
			if answers && known.Value == choice {
				id = waiting
			}
		}
	}
	asking, at := r.asking, r.answered
	question := asking != nil && at < len(asking.Questions) && r.question != "" && r.question == reaction.Message
	var row int64
	for _, posted := range r.Replied {
		if posted.ID == reaction.Message {
			row = posted.Message
		}
	}
	r.mu.Unlock()
	// A reaction a user puts on a reply, or takes off it, is stored on the reply's row when the profile lets the agent hear reactions. The
	// agent is told it at the start of the next user turn and the display shows it on the message. A reaction never starts a reply
	if row > 0 && link.Config.GetBool(gatewayconfig.ReactionsHeard) {
		g.storeReaction(ctx, link, session, row, reaction)
	}
	if reaction.Removed {
		return
	}
	// The chat notice about the reaction concerns whoever set it, and is short
	switch {
	case id != "":
		if refusal := g.settled(ctx, link, r, agent, session, message.From, id, choice); refusal != "" {
			g.notice(ctx, link, r, refusal, message.From, true)
		}
	case prompt && len(emojis) > 0:
		g.notice(ctx, link, r, "That reaction is not an answer. React with "+strs.Or(emojis)+", or type an answer.",
			message.From, true)
	case prompt:
		g.notice(ctx, link, r, "That reaction is not an answer. Type an answer instead.", message.From, true)
	case question && keyed && place < len(asking.Questions[at].Choices) && !asking.Questions[at].Multi:
		asked := asking.Questions[at]
		if err := g.answered(ctx, link, r, agent, session, asking, asked, []string{asked.Choices[place]}); err != nil {
			g.notice(ctx, link, r, strs.Full(err.Error()), message.From, true)
		}
	case question:
		g.notice(ctx, link, r, "That reaction is not an answer. React with a choice's keycap, or type its number.",
			message.From, true)
	}
}

// storeReaction stores a reaction a user set on a reply, or takes back the one they took off it. The store keeps one reaction for the
// person on a message, so a new emoji replaces the earlier one, and a removal takes the stored reaction back only when it is the emoji
// removed, as an app that swaps one emoji for another tells the new one and the removal of the old one in either order. The store takes
// a reaction set again back, so an emoji the row holds already is left as it is when an app tells the same reaction twice. An emoji with
// or without the mark that asks for its coloured form is the same emoji
func (g *Gateway) storeReaction(ctx context.Context, link *Link, session string, row int64, reaction *Reaction) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	shown, err := store.Conversation(ctx, session, sessions.Display, true)
	if err != nil {
		link.Log().Debug().Int64("message", row).Err(err).Msg("A reaction to a reply was not stored")
		return
	}
	// The emoji the person has on the row now, empty for none
	held := ""
	if at := slices.IndexFunc(shown, func(m *sessionsv1.Message) bool { return m.GetId() == row }); at >= 0 {
		for _, r := range shown[at].GetReactions() {
			if r.GetAuthor() == reactionAuthor {
				held = r.GetEmoji()
			}
		}
	}
	same := held != "" && strings.ReplaceAll(held, selector, "") == strings.ReplaceAll(reaction.Emoji, selector, "")
	// The removal of an emoji the row does not hold, and an emoji the row holds already, change nothing
	if reaction.Removed != same {
		return
	}
	// An empty emoji takes the stored reaction back
	emoji := reaction.Emoji
	if reaction.Removed {
		emoji = ""
	}
	if _, _, err := store.React(ctx, session, row, emoji, reactionAuthor); err != nil {
		link.Log().Debug().Int64("message", row).Err(err).Msg("A reaction to a reply was not stored")
	}
}

// Whether the user is the account the connection signed in as. Messages and reactions from that account are never answered
func (l *Link) self(person Person) bool {
	conn, err := l.connection()
	if err != nil {
		return false
	}
	identified, ok := conn.(Identified)
	return ok && person.ID != "" && identified.Identity().ID == person.ID
}

// The commands a user may run in app chats, in the form an app command menu lists them: the server commands for the profile except
// those turned off on the app, then the commands the chats answer themselves. Each name appears once, marked as steering the session or
// not, and with help text in the given language
func (g *Gateway) menu(link *Link, l *lang.Language) []Command {
	var out []Command
	add := func(command Command) {
		if !slices.ContainsFunc(out, func(known Command) bool { return known.Name == command.Name }) {
			command.Aliases = slices.Clone(command.Aliases)
			out = append(out, command)
		}
	}
	if g.commands != nil {
		for _, command := range g.commands.Commands(link.Config) {
			// A project command is not available in every app chat, and a menu shows the same commands to every chat. A chat working in
			// the project still runs the command when it is typed
			if !slices.Contains(command.Off, link.Platform.Name) && len(command.Folders) == 0 {
				add(Command{Name: command.Name, Aliases: command.Aliases, Usage: l.Copy("slash:"+command.Name+":usage", command.Usage),
					Help: l.Copy("slash:"+command.Name+":help", command.Help), Steers: command.Steers})
			}
		}
	}
	for _, command := range answers(link.Config) {
		command.Usage = l.Copy("slash:"+command.Name+":usage", command.Usage)
		command.Help = l.Copy("slash:"+command.Name+":help", command.Help)
		add(command)
	}
	return out
}

// Gives a connection with a command menu the commands a user may run in its chats, when they changed since the last update or the
// connection never got them
func (g *Gateway) publish(ctx context.Context, link *Link) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	menu, ok := conn.(Menu)
	if !ok {
		return
	}
	// The menu uses the profile language, and the app shows it in every chat
	commands := g.menu(link, g.language(ctx, link.Config, "", Person{}))
	var stamp strings.Builder
	for _, command := range commands {
		stamp.WriteString(command.Name)
		stamp.WriteString("\x00")
		stamp.WriteString(strings.Join(command.Aliases, ","))
		stamp.WriteString("\x00")
		stamp.WriteString(command.Usage)
		stamp.WriteString("\x00")
		stamp.WriteString(command.Help)
		stamp.WriteString("\x00")
		stamp.WriteString(strconv.FormatBool(command.Steers))
		stamp.WriteString("\x00")
	}
	link.mu.Lock()
	same := link.menu == stamp.String()
	link.mu.Unlock()
	if same {
		return
	}
	if err := menu.Menu(ctx, commands); err != nil {
		link.Log().Warn().Err(err).Msg("The app's command menu could not be set")
		return
	}
	link.mu.Lock()
	link.menu = stamp.String()
	link.mu.Unlock()
}

// Gives every connection with a command menu the current commands, each after a short interval since its last check, so a command that
// a plugin or a skill added appears there soon
func (g *Gateway) republish() {
	g.mu.Lock()
	links := make([]*Link, 0, len(g.links))
	for _, link := range g.links {
		links = append(links, link)
	}
	g.mu.Unlock()
	for _, link := range links {
		link.mu.Lock()
		due := link.state == Connected && time.Since(link.menuAt) >= menuEvery
		if due {
			link.menuAt = time.Now()
		}
		link.mu.Unlock()
		if due {
			g.publish(link.ctx, link)
		}
	}
}
