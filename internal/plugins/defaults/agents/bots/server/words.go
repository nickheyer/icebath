package server

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default page size for /bots messages/show and maximum --wait timeout in seconds
const (
	newest   = 20
	mostWait = 600
)

// Usage is the /bots usage summary: every subcommand in help order, shown with the command and on invalid subcommands.
const Usage = "[list|show|messages|message|deliveries|send|stop|resend|add|title|remove|chat|fresh|unpause|help] ..."

// Help overview printed by /bots help
const guide = "**/bots**: manage bots and exchange messages with local or remote bots.\n" +
	"\n" +
	"  `list`                         List local and peer bots with message status\n" +
	"  `show <bot>`                   Show a bot's role, session and recent messages\n" +
	"  `messages [bot]`               Show recent messages for all bots or one bot\n" +
	"  `message <id>`                 Read a full message and its reply or failure reason\n" +
	"  `deliveries [bot]`             Show what teammates are doing with a bot's unanswered messages\n" +
	"  `send [--wait <s>] <bot> <text>` Send a message; --wait waits for the reply\n" +
	"  `stop <id>`                    Stop a queued or active message\n" +
	"  `resend <id>`                  Retry a failed message\n" +
	"  `add <profile> [title]`        Register a local profile as a bot\n" +
	"  `title <bot> [title]`          Set or clear a bot's display title\n" +
	"  `remove <bot>`                 Unregister a bot, keeping its profile and session\n" +
	"  `chat <bot>`                   Find a bot's session to open in /sessions\n" +
	"  `fresh <bot>`                  Start a new bot session with its next message\n" +
	"  `unpause <bot>`                Resume bot messages before the loop cooldown ends\n" +
	"\n" +
	"Identify bots by handle (such as @icebath), title, or peer/handle. Use /bots help <command> for syntax."

// Subcommand specification for /bots
type verb struct {
	name    string
	aliases []string
	usage   string
	// Space-separated option names that take a value
	values string
	// Positional argument count after which remaining text stays raw (0 disables)
	raw int
	// Read-only commands allowed for restricted chat-app users
	reads bool
	run   func(c *call) (string, error)
}

// Parsed invocation of a /bots subcommand
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// Returns all /bots subcommands in display order.
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", reads: true, run: v.listing},
		{name: "show", usage: "show <bot>", reads: true, run: v.showing},
		{name: "messages", usage: "messages [bot]", reads: true, run: v.messaging},
		{name: "message", usage: "message <id>", reads: true, run: v.reading},
		{name: "deliveries", aliases: []string{"waiting"}, usage: "deliveries [bot]", reads: true, run: v.delivering},
		{name: "send", aliases: []string{"dm"}, usage: "send [--wait <seconds>] <bot> <text>", values: "wait", raw: 1, run: v.sending},
		{name: "stop", usage: "stop <id>", run: v.stopping},
		{name: "resend", usage: "resend <id>", run: v.resending},
		{name: "add", usage: "add <profile> [title]", raw: 1, run: v.adding},
		{name: "title", usage: "title <bot> [title]", raw: 1, run: v.titling},
		{name: "remove", usage: "remove <bot>", run: v.removing},
		{name: "chat", usage: "chat <bot>", run: v.chatting},
		{name: "fresh", usage: "fresh <bot>", run: v.freshening},
		{name: "unpause", usage: "unpause <bot>", run: v.unpausing},
	}
}

// Run executes a /bots command string and returns the response text and whether the syntax was understood.
// Chat-app gateways split long responses into multiple messages automatically, so output is not truncated here.
func (v *Verbs) Run(ctx context.Context, from From, words string) (string, bool, error) {
	return v.answered(ctx, from, words)
}

// Parses and executes a /bots command.
func (v *Verbs) answered(ctx context.Context, from From, line string) (string, bool, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return wrong(Usage, err.Error())
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		if len(words) == 1 {
			return guide, true, nil
		}
		found, ok := v.find(words[1].Text)
		if !ok {
			return unknown(words[1].Text)
		}
		return "/bots " + found.usage, true, nil
	}
	name, rest := "list", words
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		name, rest = words[0].Text, words[1:]
	}
	found, ok := v.find(name)
	if !ok {
		return unknown(name)
	}
	if slash.Asked(rest, found.raw) {
		return "/bots " + found.usage, true, nil
	}
	if from.Limited && !found.reads {
		return "", true, fmt.Errorf("Only command admins can run /bots %s here. Allowed read-only commands: %s.",
			found.name, strs.And(v.readers()))
	}
	given, err := slash.Parse("bots", found.name, found.usage, slash.Options{Values: found.values, Raw: found.raw}, line, rest)
	if err != nil {
		return err.Error(), false, nil
	}
	said, err := found.run(&call{ctx: ctx, from: from, verb: found, Given: given})
	// Return usage text with ok=false when the handler rejects the arguments
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// Formats a usage error message for /bots.
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("bots", usage, why).Error(), false, nil
}

// Formats an unknown subcommand error for /bots.
func unknown(word string) (string, bool, error) {
	return wrong(Usage, fmt.Sprintf("/bots has no command %s. Use /bots help to list commands.", strs.Typed(word)))
}

// Finds a /bots subcommand by primary name or alias.
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// Returns the names of read-only /bots subcommands in help order.
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// Returns a usage error if a subcommand that takes no arguments received any.
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/bots %s takes no arguments, so %s is not valid.", c.verb.name, strs.Typed(c.Words[0])))
}

// Formats a timestamp in local time to the minute.
func when(at time.Time) string {
	return at.Local().Format("2006-01-02 15:04")
}

// Returns a short status label for a mail delivery.
func standing(d mail.Delivery) string {
	switch d.Status {
	case mail.Queued:
		return "queued"
	case mail.Running:
		return "answering"
	case mail.Settled:
		if d.Silent {
			return "read, nothing to add"
		}
		return "answered"
	case mail.Failed:
		return "failed"
	case mail.Cancelled:
		return "stopped"
	case mail.Refused:
		return "not delivered"
	}
	return "outcome unknown"
}

// Formats one delivery summary line for /bots messages and /bots show.
func line(d mail.Delivery) string {
	return fmt.Sprintf("- `%s` %s %s → @%s, %s: %s", d.ID, when(d.Created), d.From(), d.To(), standing(d), strs.Line(d.Message))
}

// lively returns plain words describing a live Bot Session state, or "" when the state has no words.
func lively(state string) string {
	switch state {
	case relay.WaitingApproval:
		return "waiting for its user to approve a command"
	case relay.WaitingClarify:
		return "waiting for its user to answer a question"
	case relay.Paused:
		return "paused"
	}
	return ""
}

// Formats a bot's current activity, queue depth, and loop-guard cooldown into a concise status string.
func state(listed Listed) string {
	var parts []string
	switch {
	case listed.Bot.Peer != "":
		parts = append(parts, "on peer "+listed.Bot.Peer)
	case listed.Bot.Link != "":
		parts = append(parts, "on "+listed.Bot.LinkLabel+" through the relaying client")
		if listed.Bot.Online != nil && !*listed.Bot.Online {
			parts = append(parts, "offline")
		}
	case lively(listed.State) != "":
		parts = append(parts, lively(listed.State))
	case listed.Standing.Running > 0, listed.Busy:
		parts = append(parts, "answering")
	default:
		parts = append(parts, "idle")
	}
	if n := listed.Standing.Queued; n > 0 {
		parts = append(parts, strs.Count(n, "message")+" waiting")
	}
	if !listed.Standing.Paused.IsZero() {
		parts = append(parts, "loop guard pauses until "+listed.Standing.Paused.Local().Format("15:04"))
	}
	if listed.Working != "" {
		parts = append(parts, "working on "+listed.Working)
	}
	return strings.Join(parts, ", ")
}

// Formats one bot entry line for /bots list.
func botLine(listed Listed) string {
	bot := listed.Bot
	out := fmt.Sprintf("- **%s** `@%s`", bot.Name, bot.Handle)
	if bot.Role != "" && bot.Role != bot.Name {
		out += ": " + bot.Role
	}
	return out + " (" + state(listed) + ")"
}

// Handles /bots list.
func (v *Verbs) listing(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	bots, unreached, others, err := v.Roster(c.ctx, c.from)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var here, there []string
	for _, listed := range bots {
		if listed.Bot.Peer != "" {
			there = append(there, botLine(listed))
		} else {
			here = append(here, botLine(listed))
		}
	}
	if len(here) == 0 {
		b.WriteString("No local bots yet.")
	} else {
		b.WriteString("**Local bots**\n" + strings.Join(here, "\n"))
	}
	if len(there) > 0 || len(unreached) > 0 {
		b.WriteString("\n\n**Peer bots**")
		for _, item := range there {
			b.WriteString("\n" + item)
		}
		for _, peer := range unreached {
			b.WriteString("\n- peer " + strs.Filled(peer.Peer, "list") + ": " + peer.Why)
		}
	}
	if len(others) > 0 {
		b.WriteString("\n\nProfiles not registered as bots: " + strs.And(others) + ". Run `/bots add <profile>` to register a bot.")
	}
	return b.String(), nil
}

// Handles /bots show <bot>.
func (v *Verbs) showing(c *call) (string, error) {
	word, err := c.One("Provide the bot name or handle to show.")
	if err != nil {
		return "", err
	}
	bot, messages, err := v.Bot(c.ctx, c.from, word, newest)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "**%s** `@%s` (%s)", bot.Bot.Name, bot.Bot.Handle, state(bot))
	if bot.Bot.Role != "" {
		b.WriteString("\n" + bot.Bot.Role)
	}
	if bot.Bot.Peer == "" {
		if bot.Bot.Teammate {
			b.WriteString("\nTeammate rules are enabled: this Bot Session can message other bots.")
		} else {
			b.WriteString("\nTeammate rules are disabled: this Bot Session cannot message other bots.")
		}
		if bot.Chat != nil {
			fmt.Fprintf(&b, "\nBot Session: session `%s`, %s, last active %s. Run `/sessions @%s %s` to open it.", bot.Chat.GetId(),
				strs.Count(int(bot.Chat.GetMessages()), "message"), when(bot.Chat.GetUpdated().AsTime()), bot.Bot.Profile, bot.Chat.GetId())
			if bot.Preview != "" {
				b.WriteString("\nNewest: " + bot.Preview)
			}
		} else {
			b.WriteString("\nNo Bot Session yet.")
		}
		if newest := bot.Newest; newest != nil {
			fmt.Fprintf(&b, "\nNewest session: %s, last active %s.", strs.Filled(newest.GetTitle(), strs.Line(newest.GetPreview()),
				newest.GetId()), when(newest.GetUpdated().AsTime()))
		}
	}
	if len(messages) > 0 {
		b.WriteString("\n\n**Messages**")
		for _, d := range messages {
			b.WriteString("\n" + line(d))
		}
	}
	return b.String(), nil
}

// Handles /bots messages [bot].
func (v *Verbs) messaging(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Provide at most one bot, or omit it to list messages for all bots.")
	}
	word := ""
	if len(c.Words) == 1 {
		word = c.Words[0]
	}
	messages, err := v.Messages(c.ctx, c.from, word, nil, newest, time.Time{})
	if err != nil {
		return "", err
	}
	if len(messages) == 0 {
		return "No messages yet.", nil
	}
	lines := make([]string, len(messages))
	for i, d := range messages {
		lines[i] = line(d)
	}
	return strings.Join(lines, "\n") + "\n\nUse `/bots message <id>` to read a full message.", nil
}

// Resolves a full message ID or unique ID prefix from recent deliveries.
func (v *Verbs) message(c *call) (mail.Delivery, error) {
	word, err := c.One("Provide a message ID from /bots messages.")
	if err != nil {
		return mail.Delivery{}, err
	}
	word = strings.ToLower(strings.TrimSpace(word))
	if mail.Shaped(word) {
		return v.Message(c.ctx, c.from, word, 0)
	}
	// A scoped caller resolves a prefix only among the messages it may read, so a prefix never reveals another profile's message.
	filter := mail.Filter{Limit: 500}
	if c.from.Scoped {
		filter.Profile, filter.Bearer = v.settings(c.from).Profile(), v.bearer(c.from)
	}
	recent, err := v.store.List(c.ctx, filter)
	if err != nil {
		return mail.Delivery{}, err
	}
	var hits []mail.Delivery
	for _, d := range recent {
		if strings.HasPrefix(d.ID, word) {
			hits = append(hits, d)
		}
	}
	switch len(hits) {
	case 1:
		return v.Message(c.ctx, c.from, hits[0].ID, 0)
	case 0:
		return mail.Delivery{}, mail.ErrNoDelivery
	}
	return mail.Delivery{}, fmt.Errorf("%d messages start with ID prefix %s. Provide a longer prefix.", len(hits), word)
}

// stripWord returns plain words describing a delivery strip state, or "" when the state has no words.
func stripWord(state string) string {
	switch state {
	case "queued":
		return "queued"
	case "claimed":
		return "about to retry"
	case "working":
		return "being answered"
	case "waiting_on_you":
		return "waiting on its user"
	case "failed":
		return "failed"
	}
	return ""
}

// Handles /bots deliveries [bot].
func (v *Verbs) delivering(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Provide at most one bot, or omit it for this profile's bot.")
	}
	word := ""
	if len(c.Words) == 1 {
		word = c.Words[0]
	}
	bot, rows, err := v.Deliveries(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "@" + bot.Handle + " is not waiting on any teammate.", nil
	}
	lines := make([]string, len(rows))
	for i, row := range rows {
		d := row.Delivery
		label := stripWord(row.State)
		switch {
		case row.WaitingOn != "":
			label += " (" + row.WaitingOn + ")"
		case row.State == "failed" && row.Reason == mail.Unsure:
			label += ", outcome unknown, so do not resend"
		case row.State == "failed":
			label += ": " + strs.Line(strs.Filled(row.Error, reasoned(lang.English(), row.Reason)))
		}
		lines[i] = fmt.Sprintf("- `%s` %s → @%s, %s: %s", d.ID, when(d.Updated), mail.HandleOf(d.Target), label, row.Preview)
	}
	return "**@" + bot.Handle + " is waiting on**\n" + strings.Join(lines, "\n"), nil
}

// Handles /bots message <id>.
func (v *Verbs) reading(c *call) (string, error) {
	d, err := v.message(c)
	if err != nil {
		return "", err
	}
	return whole(d), nil
}

// Formats the full details, body, and reply or error for a single delivery.
func whole(d mail.Delivery) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Message `%s` from %s to @%s, %s, sent %s.", d.ID, d.From(), d.To(), standing(d), when(d.Created))
	b.WriteString("\n\n" + strings.TrimSpace(d.Message))
	switch {
	case d.Reply != "":
		b.WriteString("\n\n**Reply**\n" + d.Reply)
	case d.Error != "":
		b.WriteString("\n\n" + d.Error)
	case d.Reason != "":
		b.WriteString("\n\n" + reasoned(lang.English(), d.Reason))
	}
	return b.String()
}

// Handles /bots send [--wait <seconds>] <bot> <text>.
func (v *Verbs) sending(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Provide the bot and the message text.")
	}
	wait := 0
	if given := c.Value("wait"); given != "" {
		seconds, err := strconv.Atoi(given)
		if err != nil || seconds < 0 || seconds > mostWait {
			return "", c.Wrong(fmt.Sprintf("--wait takes a duration in seconds, up to %d.", mostWait))
		}
		wait = seconds
	}
	sent, _, err := v.Send(c.ctx, c.from, c.Words[0], c.Text(1), "", time.Duration(wait)*time.Second)
	if err != nil {
		return "", err
	}
	if mail.Ended(sent.Status) {
		return whole(sent), nil
	}
	return fmt.Sprintf("Sent to @%s as `%s` (%s). Run `/bots message %s` to read the reply once ready.", sent.To(), sent.ID,
		standing(sent), sent.ID), nil
}

// Handles /bots stop <id>.
func (v *Verbs) stopping(c *call) (string, error) {
	d, err := v.message(c)
	if err != nil {
		return "", err
	}
	stopped, err := v.Stop(c.ctx, c.from, d.ID, "")
	if err != nil {
		return "", err
	}
	if mail.Ended(stopped.Status) {
		return "Stopped the message to @" + stopped.To() + ".", nil
	}
	return "Stopping the message to @" + stopped.To() + ".", nil
}

// Handles /bots resend <id>.
func (v *Verbs) resending(c *call) (string, error) {
	d, err := v.message(c)
	if err != nil {
		return "", err
	}
	sent, err := v.Resend(c.ctx, c.from, d.ID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Resent to @%s as `%s` (%s).", sent.To(), sent.ID, standing(sent)), nil
}

// Handles /bots add <profile> [title].
func (v *Verbs) adding(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Provide the profile to register as a bot.")
	}
	var title *string
	if len(c.Words) > 1 {
		text := c.Text(1)
		title = &text
	}
	listed, existed, err := v.Add(c.ctx, c.from, c.Words[0], title)
	if err != nil {
		return "", err
	}
	if existed {
		return fmt.Sprintf("@%s is already a bot, shown as %s.", listed.Bot.Handle, listed.Bot.Name), nil
	}
	return fmt.Sprintf("@%s is now registered as a bot, shown as %s. Teammates will see it on their next messages.", listed.Bot.Handle,
		listed.Bot.Name), nil
}

// Handles /bots title <bot> [title].
func (v *Verbs) titling(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Provide the bot, then its title. Omit the title to clear it.")
	}
	bot, err := v.local(c.ctx, c.Words[0])
	if err != nil {
		return "", err
	}
	title := c.Text(1)
	listed, _, err := v.Add(c.ctx, c.from, bot.Profile, &title)
	if err != nil {
		return "", err
	}
	if listed.Bot.Title == "" {
		return fmt.Sprintf("Cleared title for @%s, now shown as %s.", listed.Bot.Handle, listed.Bot.Name), nil
	}
	return fmt.Sprintf("@%s is now shown as %s.", listed.Bot.Handle, listed.Bot.Name), nil
}

// Handles /bots remove <bot>.
func (v *Verbs) removing(c *call) (string, error) {
	word, err := c.One("Provide the bot to remove from the roster.")
	if err != nil {
		return "", err
	}
	bot, err := v.Remove(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Removed @%s from the roster. Its profile and Bot Session remain intact. Run `/bots add %s` to re-register.",
		bot.Handle, bot.Profile), nil
}

// Handles /bots chat <bot>.
func (v *Verbs) chatting(c *call) (string, error) {
	word, err := c.One("Provide the bot name to open its Bot Session.")
	if err != nil {
		return "", err
	}
	bot, chat, err := v.Chat(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The Bot Session for @%s is `%s`. Run `/sessions @%s %s` to open it.", bot.Handle, chat.GetId(), bot.Profile,
		chat.GetId()), nil
}

// Handles /bots fresh <bot>.
func (v *Verbs) freshening(c *call) (string, error) {
	word, err := c.One("Provide the bot name to archive its Bot Session.")
	if err != nil {
		return "", err
	}
	bot, had, err := v.Fresh(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	if !had {
		return "@" + bot.Handle + " does not have a Bot Session yet.", nil
	}
	return "Archived the Bot Session for @" + bot.Handle + ". The next message will start a new session.", nil
}

// Handles /bots unpause <bot>.
func (v *Verbs) unpausing(c *call) (string, error) {
	word, err := c.One("Provide the bot name to lift its loop-guard cooldown.")
	if err != nil {
		return "", err
	}
	bot, paused, err := v.Unpause(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	if !paused {
		return "The loop guard for @" + bot.Handle + " is not paused.", nil
	}
	return "@" + bot.Handle + " can receive messages from other bots again.", nil
}
