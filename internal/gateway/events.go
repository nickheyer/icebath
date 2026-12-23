package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// menuEvery is how often platform command menus are checked for updates.
const menuEvery = time.Minute

// selector is the emoji variation selector (U+FE0F) that may appear on reaction emoji.
const selector = "\uFE0F"

// reactionAuthor is the author key used when storing user reactions in the session transcript.
const reactionAuthor = "user"

// event dispatches a non-message platform event hook in the background.
func (g *Gateway) event(ctx context.Context, link *Link, kind string, payload map[string]any) {
	if g.hooks == nil || !g.hooks.Has(link.Config, hooks.GatewayPlatformEvent) {
		return
	}
	event := hooks.PlatformEvent{Platform: link.Platform.Name, Kind: kind, Payload: payload}
	g.background(func() { g.hooks.Fire(context.WithoutCancel(ctx), link.Config, event) })
}

// started dispatches GatewayStartup hooks in the background for each scheduled profile.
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

// reacted handles incoming reaction events: firing hooks, storing reply reactions, and answering pending prompts or questions.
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
	choice, answers := reactionAnswers()[strings.ReplaceAll(reaction.Emoji, selector, "")]
	place, keyed := keycapOf(reaction.Emoji)
	r.mu.Lock()
	id, session, prompt := "", r.Session, false
	var emojis []string
	for waiting, shown := range r.prompts {
		if shown.message != reaction.Message || !r.prompted[waiting] {
			continue
		}
		prompt = true
		// Collect bot-seeded reaction options shown under this prompt.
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
	// Persist reactions on bot replies when enabled; reactions never trigger a new turn.
	if row > 0 && link.Config.GetBool(gatewayconfig.ReactionsHeard) {
		g.storeReaction(ctx, link, session, row, reaction)
	}
	if reaction.Removed {
		return
	}
	// Send a brief ephemeral notice to the reacting user, never to another bot, since in a room of bots it would become the next
	// bot's input.
	told := func(text string) {
		if !message.From.Bot {
			g.notice(ctx, link, r, text, message.From, true)
		}
	}
	switch {
	case id != "":
		quiet := silenced(r, message.From, id)
		if refusal := g.settled(ctx, link, r, agent, session, message.From, id, choice); refusal != "" && !quiet {
			told(refusal)
		}
	case prompt && len(emojis) > 0:
		told("Invalid reaction. React with " + strs.Or(emojis) + ", or type an answer.")
	case prompt:
		told("Invalid reaction. Type an answer instead.")
	case question && keyed && place < len(asking.Questions[at].Choices) && !asking.Questions[at].Multi:
		if refusal := g.questionRefusal(link, r, message.From); refusal != "" {
			told(refusal)
			return
		}
		asked := asking.Questions[at]
		if err := g.answered(ctx, link, r, agent, session, asking, asked, []string{asked.Choices[place]}); err != nil {
			told(strs.Full(err.Error()))
		}
	case question:
		told("Invalid reaction. React with an option keycap, or type its number.")
	}
}

// storeReaction updates the user's stored reaction on a reply row, ignoring duplicate additions and unmatched removals.
func (g *Gateway) storeReaction(ctx context.Context, link *Link, session string, row int64, reaction *Reaction) {
	store, err := g.store(link.Config)
	if err != nil {
		return
	}
	shown, err := store.Conversation(ctx, session, sessions.Display, true)
	if err != nil {
		link.Log().Debug().Int64("message", row).Err(err).Msg("Could not store reply reaction")
		return
	}
	// Current reaction emoji stored for this user on the row, if any.
	held := ""
	if at := slices.IndexFunc(shown, func(m *sessionsv1.Message) bool { return m.GetId() == row }); at >= 0 {
		for _, r := range shown[at].GetReactions() {
			if r.GetAuthor() == reactionAuthor {
				held = r.GetEmoji()
			}
		}
	}
	same := held != "" && strings.ReplaceAll(held, selector, "") == strings.ReplaceAll(reaction.Emoji, selector, "")
	// Ignore removing an absent emoji or re-adding the currently stored emoji.
	if reaction.Removed != same {
		return
	}
	// An empty emoji clears the stored reaction.
	emoji := reaction.Emoji
	if reaction.Removed {
		emoji = ""
	}
	if _, _, err := store.React(ctx, session, row, emoji, reactionAuthor); err != nil {
		link.Log().Debug().Int64("message", row).Err(err).Msg("Could not store reply reaction")
	}
}

// self reports whether person matches the connection's own bot account.
func (l *Link) self(person Person) bool {
	conn, err := l.connection()
	if err != nil {
		return false
	}
	identified, ok := conn.(Identified)
	return ok && person.ID != "" && identified.Identity().ID == person.ID
}

// menu builds the localized command list of link's chat app from the commands that chat app is offered.
func (g *Gateway) menu(link *Link, l *lang.Language) []Command {
	var out []Command
	add := func(command Command) {
		if !slices.ContainsFunc(out, func(known Command) bool { return known.Name == command.Name }) {
			command.Aliases = slices.Clone(command.Aliases)
			out = append(out, command)
		}
	}
	if g.commands != nil {
		// The menu holds the commands this chat app is offered, by the rule that decides what runs there. With no folder named, that
		// leaves out the commands of a project, which a person can still type in a session of that project.
		for _, command := range g.commands.Offered(link.Config, surface.Client{Surface: link.Platform.Name}, "") {
			add(Command{Name: command.Name, Aliases: command.Aliases, Usage: l.Copy("slash:"+command.Name+":usage", command.Usage),
				Help: l.Copy("slash:"+command.Name+":help", command.Help), Steers: command.Steers, Skill: command.Skill})
		}
	}
	for _, command := range answers(link.Config) {
		command.Usage = l.Copy("slash:"+command.Name+":usage", command.Usage)
		command.Help = l.Copy("slash:"+command.Name+":help", command.Help)
		add(command)
	}
	return out
}

// Menu returns the commands the gateway offers on the chat app named platform for cfg's profile, localized in the profile language,
// exactly as it publishes them to command menus, or nil when no chat app has that name.
func (g *Gateway) Menu(ctx context.Context, cfg *config.Config, platform string) []Command {
	found, ok := g.Platform(cfg, platform)
	if !ok {
		return nil
	}
	return g.menu(&Link{Config: cfg, Platform: found}, g.language(ctx, cfg, "", Person{}))
}

// publish updates the platform command menu when the serialized command list changes.
func (g *Gateway) publish(ctx context.Context, link *Link) {
	conn, err := link.connection()
	if err != nil {
		return
	}
	menu, ok := conn.(Menu)
	if !ok {
		return
	}
	// Command menus are global per profile, so use the profile language.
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
		stamp.WriteString(strconv.FormatBool(command.Skill))
		stamp.WriteString("\x00")
	}
	link.mu.Lock()
	same := link.menu == stamp.String()
	link.mu.Unlock()
	if same {
		return
	}
	if err := menu.Menu(ctx, commands); err != nil {
		link.Log().Warn().Err(err).Msg("Could not update app command menu")
		return
	}
	link.mu.Lock()
	link.menu = stamp.String()
	link.mu.Unlock()
}

// republish refreshes command menus on connected links after menuEvery.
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
