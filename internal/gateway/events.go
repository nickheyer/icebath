package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often the commands an app with a menu of its own lists are looked at again for a change
const menuEvery = time.Minute

// The mark after an emoji that asks for its coloured form, which a reaction may carry or not
var selector = string(rune(0xFE0F))

// Tells the hooks of the events of chat apps something an app told beside the messages people write, such as a reaction or a message
// changed, in the background so no hook holds up the chat
func (g *Gateway) event(ctx context.Context, link *Link, kind string, payload map[string]any) {
	if g.hooks == nil || !g.hooks.Has(link.Config, hooks.GatewayPlatformEvent) {
		return
	}
	event := hooks.PlatformEvent{Platform: link.Platform.Name, Kind: kind, Payload: payload}
	g.background(func() { g.hooks.Fire(context.WithoutCancel(ctx), link.Config, event) })
}

// Tells the hooks of each profile this icebath runs that its chat apps start, with the apps the profile turned on and set up, in the
// background so no hook holds the connections up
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
			if g.wanted(cfg, platform) {
				names = append(names, platform.Name)
			}
		}
		event := hooks.GatewayStarted{Platforms: names, Profile: cfg.Profile()}
		g.background(func() { g.hooks.Fire(context.WithoutCancel(ctx), cfg, event) })
	}
}

// What comes of a reaction a person set on a message or took off it, where the profile lets the person in there; the bot's own, such as
// those it set under a prompt, come to nothing. The hooks of the events of chat apps hear of it. One set on an approval prompt that waits
// for the person answers it in the emoji of an answer the prompt takes, and one set on the question that waits for the person answers it
// in the keycap of a choice; another emoji there is told it answers nothing
func (g *Gateway) reacted(ctx context.Context, link *Link, message Message) {
	reaction := message.Reaction
	if link.self(message.From) || !link.Lets(message.Chat, message.From) {
		return
	}
	g.event(ctx, link, "reaction", map[string]any{"chat_id": message.Chat.ID, "thread_id": message.Chat.Thread,
		"message_id": reaction.Message, "user_id": message.From.ID, "emojis": []string{reaction.Emoji}, "removed": reaction.Removed})
	if reaction.Removed {
		return
	}
	agent, ok := g.agent()
	if !ok {
		return
	}
	g.mu.Lock()
	r := g.routes[g.key(link, message.Chat, message.From)]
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
	replied := slices.Contains(r.Replied, reaction.Message)
	r.mu.Unlock()
	// What the chat is told of the reaction concerns the one who set it, and is short
	switch {
	case id != "":
		if refusal := g.settled(ctx, link, r, agent, session, message.From, id, choice); refusal != "" {
			g.notice(ctx, link, r, refusal, message.From, true)
		}
	case prompt && len(emojis) > 0:
		g.notice(ctx, link, r, "That reaction answers nothing. React with "+strs.Or(emojis)+", or write the word of an answer.",
			message.From, true)
	case prompt:
		g.notice(ctx, link, r, "That reaction answers nothing. Write the word of an answer.", message.From, true)
	case question && keyed && place < len(asking.Questions[at].Choices) && !asking.Questions[at].Multi:
		asked := asking.Questions[at]
		if err := g.answered(ctx, link, r, agent, session, asking, asked, []string{asked.Choices[place]}); err != nil {
			g.notice(ctx, link, r, strs.Full(err.Error()), message.From, true)
		}
	case question:
		g.notice(ctx, link, r, "That reaction answers nothing. React with the keycap of a choice, or write the number of your choice.",
			message.From, true)
	case replied && link.Config.GetBool(gatewayconfig.ReactionsHeard):
		// The agent is told of a reaction on one of its replies with its next reply, which the reaction does not start
		who := strs.Filled(message.From.Name, "The person")
		note := "[" + who + " reacted with " + reaction.Emoji + " to one of your replies in the chat.]"
		if err := agent.Send(ctx, session, Said{Text: note, Platform: link.Platform.Name, Note: true}); err != nil {
			link.Log().Debug().Str("chat", message.Chat.ID).Err(err).Msg("A reaction to a reply was not told to the agent")
		}
	}
}

// Whether the person is the account the connection is signed in as, whose own messages and reactions are nothing to answer
func (l *Link) self(person Person) bool {
	conn, err := l.connection()
	if err != nil {
		return false
	}
	identified, ok := conn.(Identified)
	return ok && person.ID != "" && identified.Identity().ID == person.ID
}

// The commands a person may run in the chats of the app, as an app with a menu of commands of its own lists them: those of the server
// for the profile, but for those turned off on the app, then those the chats answer themselves, each name once, each saying whether it
// steers the session, their help said in the language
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
			// A command of a project is no command of every chat of the app, which a menu offers alike; a chat working in the project still
			// runs it typed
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

// Hands a connection with a menu of commands the commands a person may run in its chats, when they changed since it was last handed
// them or it never was
func (g *Gateway) publish(ctx context.Context, link *Link) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	menu, ok := conn.(Menu)
	if !ok {
		return
	}
	// The menu speaks the language of the profile, which the app shows every chat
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
		link.Log().Warn().Err(err).Msg("The app's menu of commands could not be set")
		return
	}
	link.mu.Lock()
	link.menu = stamp.String()
	link.mu.Unlock()
}

// Hands every connection with a menu of commands the commands as they stand now, each once a little while passed since it was last
// looked at, so a command a plugin or a skill brought shows there soon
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
