package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most characters an answer to /bots typed in a session or a chat app holds, which one message of a chat app takes
const chatLength = 3800

// Messages /bots messages and /bots show list, and most seconds /bots send waits for an answer
const (
	newest   = 20
	mostWait = 600
)

// Verbs of /bots as a usage error names them
const overview = "[list|show|messages|message|send|stop|resend|add|title|remove|chat|fresh|unpause|help] …"

// The commands of /bots, each with what it does, and how to learn what one takes
const guide = "**/bots**: the profiles that are bots, which message each other, and the bots of your peers.\n" +
	"\n" +
	"  `list`                          The bots of this icebath and of your peers, with how their messages stand\n" +
	"  `show <bot>`                    A bot: its role, its Bot Session and its newest messages\n" +
	"  `messages [bot]`                The newest messages to and from the bots, or to and from one\n" +
	"  `message <id>`                  One message whole, with its reply or why it got none\n" +
	"  `send [--wait <s>] <bot> <text>` Send a message the bot answers in its Bot Session; --wait waits for the answer\n" +
	"  `stop <id>`                     Stop a message that waits or is being answered\n" +
	"  `resend <id>`                   Send a message that did not get through again\n" +
	"  `add <profile> [title]`         Make a profile of this icebath a bot, with the title it shows\n" +
	"  `title <bot> [title]`           Give a bot another title, or none\n" +
	"  `remove <bot>`                  Take a bot off the roster; its profile and its Bot Session stay\n" +
	"  `chat <bot>`                    The Bot Session of a bot, to open in /sessions\n" +
	"  `fresh <bot>`                   Put the Bot Session of a bot aside, so its next message starts a new one\n" +
	"  `unpause <bot>`                 Let the messages of other bots in again before the pause of its loop guard is over\n" +
	"\n" +
	"A bot is named by its handle, such as @icebath, by its title, or as peer/handle for a bot of a peer. `/bots help <command>` shows " +
	"what a command takes."

// A verb of /bots: its name and the names it also answers to, what it takes as /bots help shows it, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	// Names of the options that take one value, separated by spaces
	values string
	// Words of its own after which the rest of the line is its text as typed; none for zero
	raw int
	// It only reads, so a person a chat app limits to some of its commands runs it too
	reads bool
	run   func(c *call) (string, error)
}

// One run of a verb: the context, who runs it, the verb, and what it was given in the line as typed
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// Verbs of /bots, each with what it takes and does, in the order /bots help names them
func (v *Verbs) catalog() []verb {
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", reads: true, run: v.listing},
		{name: "show", usage: "show <bot>", reads: true, run: v.showing},
		{name: "messages", usage: "messages [bot]", reads: true, run: v.messaging},
		{name: "message", usage: "message <id>", reads: true, run: v.reading},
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

// Runs the words that follow /bots: what they answered, or ok false with what the verb takes when they are not understood. Typed in a
// session or a chat app, the answer is cut to what one message of a chat app takes
func (v *Verbs) Run(ctx context.Context, from From, words string) (string, bool, error) {
	said, ok, err := v.answered(ctx, from, words)
	if !from.Chat {
		return said, ok, err
	}
	if err != nil {
		return "", ok, errors.New(clipped(err.Error()))
	}
	return clipped(said), ok, nil
}

// The answer as a session or a chat app shows it: at most chatLength characters, its start and its end kept and the cut said between them
func clipped(text string) string {
	return strs.Middle(text, chatLength*3/4, chatLength/4, func(omitted, _ int) string {
		return fmt.Sprintf("\n… (%d characters left out here; the Bots screen of the terminal app shows the whole answer)\n", omitted)
	})
}

// What the line answers, uncut
func (v *Verbs) answered(ctx context.Context, from From, line string) (string, bool, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return wrong(overview, err.Error())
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
		return "", true, fmt.Errorf("Only the command admins may run /bots %s here. You may run the /bots commands that read: %s.",
			found.name, strs.And(v.readers()))
	}
	given, err := slash.Parse("bots", found.name, found.usage, slash.Options{Values: found.values, Raw: found.raw}, line, rest)
	if err != nil {
		return err.Error(), false, nil
	}
	said, err := found.run(&call{ctx: ctx, from: from, verb: found, Given: given})
	// A usage error of the verb is words it did not understand, answered with what it takes
	if usage, kept := slash.Answered(said, err); err != nil && kept == nil {
		return usage, false, nil
	}
	return said, true, err
}

// Words not understood: what the verb takes, then why the words given don't fit it
func wrong(usage, why string) (string, bool, error) {
	return slash.Wrong("bots", usage, why).Error(), false, nil
}

// Words that name no verb of /bots
func unknown(word string) (string, bool, error) {
	return wrong(overview, fmt.Sprintf("/bots has no command %s. /bots help lists the commands.", strs.Typed(word)))
}

// Verb the word names, by its name or one it also answers to
func (v *Verbs) find(word string) (verb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word || slices.Contains(found.aliases, word) {
			return found, true
		}
	}
	return verb{}, false
}

// Names of the verbs that only read, in the order /bots help names them
func (v *Verbs) readers() []string {
	var names []string
	for _, found := range v.catalog() {
		if found.reads {
			names = append(names, found.name)
		}
	}
	return append(names, "help")
}

// Usage error of a verb that takes no words when it was given some, nil otherwise
func (c *call) bare() error {
	if len(c.Words) == 0 {
		return nil
	}
	return c.Wrong(fmt.Sprintf("/bots %s takes no words, and %s is none it takes.", c.verb.name, strs.Typed(c.Words[0])))
}

// Time as the lines of /bots give it, to the minute in the zone of this computer
func when(at time.Time) string {
	return at.Local().Format("2006-01-02 15:04")
}

// How a message stands, in a few words
func standing(d mail.Delivery) string {
	switch d.Status {
	case mail.Queued:
		return "waits"
	case mail.Running:
		return "is being answered"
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
	return "outcome not known"
}

// One line of a message in a list
func line(d mail.Delivery) string {
	return fmt.Sprintf("- `%s` %s %s → @%s, %s: %s", d.ID[:12], when(d.Created), d.From(), d.To(), standing(d),
		strs.Clip(strs.Line(d.Message), 60))
}

// How the bot stands, in a few words: what it does now, what waits for it and whether its loop guard holds
func state(listed Listed) string {
	var parts []string
	switch {
	case listed.Bot.Peer != "":
		parts = append(parts, "on the peer "+listed.Bot.Peer)
	case listed.Standing.Running > 0, listed.Busy:
		parts = append(parts, "answering")
	default:
		parts = append(parts, "idle")
	}
	if n := listed.Standing.Queued; n > 0 {
		parts = append(parts, strs.Count(n, "message")+" waiting")
	}
	if !listed.Standing.Paused.IsZero() {
		parts = append(parts, "loop guard holds until "+listed.Standing.Paused.Local().Format("15:04"))
	}
	if listed.Working != "" {
		parts = append(parts, "working on "+listed.Working)
	}
	return strings.Join(parts, ", ")
}

// One line of a bot in the roster
func botLine(listed Listed) string {
	bot := listed.Bot
	out := fmt.Sprintf("- **%s** `@%s`", bot.Name, bot.Handle)
	if bot.Role != "" && bot.Role != bot.Name {
		out += " — " + bot.Role
	}
	return out + " (" + state(listed) + ")"
}

// The bots of this icebath and of the peers, with how they stand, the peers whose bots could not be read, and the profiles that are no bot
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
		b.WriteString("No profile of this icebath is a bot yet. `/bots add <profile>` makes one.")
	} else {
		b.WriteString("**Bots of this icebath**\n" + strings.Join(here, "\n"))
	}
	if len(there) > 0 || len(unreached) > 0 {
		b.WriteString("\n\n**Bots of your peers**")
		for _, item := range there {
			b.WriteString("\n" + item)
		}
		for _, peer := range unreached {
			b.WriteString("\n- the peer " + strs.Filled(peer.Peer, "list") + ": " + peer.Why)
		}
	}
	if len(others) > 0 {
		b.WriteString("\n\nProfiles that are no bot: " + strs.And(others) + ". `/bots add <profile>` makes one a bot.")
	}
	return b.String(), nil
}

// A bot whole: its role, its Bot Session, how its messages stand and its newest messages
func (v *Verbs) showing(c *call) (string, error) {
	word, err := c.One("Name the bot to show.")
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
			b.WriteString("\nIts Bot Session knows its teammates and may message them.")
		} else {
			b.WriteString("\nIts teammate rules are off, so its Bot Session does not message other bots.")
		}
		if bot.Chat != nil {
			fmt.Fprintf(&b, "\nBot Session: session `%s`, %s, last active %s. `/sessions @%s %s` opens it.", bot.Chat.GetId(),
				strs.Count(int(bot.Chat.GetMessages()), "message"), when(bot.Chat.GetUpdated().AsTime()), bot.Bot.Profile, bot.Chat.GetId())
			if bot.Preview != "" {
				b.WriteString("\nNewest: " + bot.Preview)
			}
		} else {
			b.WriteString("\nNo Bot Session yet: its first message makes one.")
		}
		if newest := bot.Newest; newest != nil {
			fmt.Fprintf(&b, "\nNewest session: %s, last active %s.", strs.Filled(newest.GetTitle(), strs.Clip(strs.Line(newest.GetPreview()), 60),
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

// The newest messages to and from the bots, or to and from one
func (v *Verbs) messaging(c *call) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Name one bot, or none for every bot.")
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
	return strings.Join(lines, "\n") + "\n\n`/bots message <id>` shows one whole.", nil
}

// The message of the id, or of the one id that starts with the words
func (v *Verbs) message(c *call) (mail.Delivery, error) {
	word, err := c.One("Name the message by its id, as /bots messages lists it.")
	if err != nil {
		return mail.Delivery{}, err
	}
	word = strings.ToLower(strings.TrimSpace(word))
	if mail.Shaped(word) {
		return v.Message(c.ctx, c.from, word, 0)
	}
	recent, err := v.store.List(c.ctx, mail.Filter{Limit: 500})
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
		return hits[0], nil
	case 0:
		return mail.Delivery{}, mail.ErrNoDelivery
	}
	return mail.Delivery{}, fmt.Errorf("%d messages have ids that start with %s. Give more of the id.", len(hits), word)
}

// One message whole
func (v *Verbs) reading(c *call) (string, error) {
	d, err := v.message(c)
	if err != nil {
		return "", err
	}
	return whole(d), nil
}

// A message whole, as /bots message and /bots send give it
func whole(d mail.Delivery) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Message `%s` from %s to @%s, %s, sent %s.", d.ID, d.From(), d.To(), standing(d), when(d.Created))
	b.WriteString("\n\n" + strings.TrimSpace(d.Message))
	switch {
	case d.Reply != "":
		b.WriteString("\n\n**Reply**\n" + d.Reply)
	case d.Error != "":
		b.WriteString("\n\n" + d.Error)
	}
	return b.String()
}

// Sends the text to the bot, waiting for the answer as long as asked
func (v *Verbs) sending(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the bot, then write the message.")
	}
	wait := 0
	if given := c.Value("wait"); given != "" {
		seconds, err := strconv.Atoi(given)
		if err != nil || seconds < 0 || seconds > mostWait {
			return "", c.Wrong(fmt.Sprintf("--wait takes the seconds to wait for the answer, %d at most.", mostWait))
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
	return fmt.Sprintf("Sent to @%s as `%s`; it %s. `/bots message %s` shows its answer once it comes.", sent.To(), sent.ID[:12],
		standing(sent), sent.ID[:12]), nil
}

// Stops the message of the id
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
	return "The message to @" + stopped.To() + " is being stopped.", nil
}

// Sends the message of the id again
func (v *Verbs) resending(c *call) (string, error) {
	d, err := v.message(c)
	if err != nil {
		return "", err
	}
	sent, err := v.Resend(c.ctx, c.from, d.ID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Sent to @%s again as `%s`; it %s.", sent.To(), sent.ID[:12], standing(sent)), nil
}

// Makes the profile a bot, with the title given
func (v *Verbs) adding(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Name the profile to make a bot.")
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
		return fmt.Sprintf("@%s is a bot already, shown as %s.", listed.Bot.Handle, listed.Bot.Name), nil
	}
	return fmt.Sprintf("@%s is a bot now, shown as %s. Its teammates know of it from their next message.", listed.Bot.Handle,
		listed.Bot.Name), nil
}

// Gives the bot another title, or none
func (v *Verbs) titling(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Name the bot, then its title, or nothing to take its title away.")
	}
	bot, err := v.local(c.Words[0])
	if err != nil {
		return "", err
	}
	title := c.Text(1)
	listed, _, err := v.Add(c.ctx, c.from, bot.Profile, &title)
	if err != nil {
		return "", err
	}
	if listed.Bot.Title == "" {
		return fmt.Sprintf("@%s has no title now, so it is shown as %s.", listed.Bot.Handle, listed.Bot.Name), nil
	}
	return fmt.Sprintf("@%s is shown as %s now.", listed.Bot.Handle, listed.Bot.Name), nil
}

// Takes the bot off the roster
func (v *Verbs) removing(c *call) (string, error) {
	word, err := c.One("Name the bot to take off the roster.")
	if err != nil {
		return "", err
	}
	bot, err := v.Remove(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("@%s is off the roster. Its profile and its Bot Session stay, and `/bots add %s` makes it a bot again.", bot.Handle,
		bot.Profile), nil
}

// The Bot Session of the bot, made when it has none
func (v *Verbs) chatting(c *call) (string, error) {
	word, err := c.One("Name the bot whose Bot Session to give.")
	if err != nil {
		return "", err
	}
	bot, chat, err := v.Chat(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The Bot Session of @%s is the session `%s`. `/sessions @%s %s` opens it.", bot.Handle, chat.GetId(), bot.Profile,
		chat.GetId()), nil
}

// Puts the Bot Session of the bot aside
func (v *Verbs) freshening(c *call) (string, error) {
	word, err := c.One("Name the bot whose Bot Session to put aside.")
	if err != nil {
		return "", err
	}
	bot, had, err := v.Fresh(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	if !had {
		return "@" + bot.Handle + " has no Bot Session yet: its first message makes one.", nil
	}
	return "The Bot Session of @" + bot.Handle + " was put aside, archived. Its next message starts a new one.", nil
}

// Lets the messages of bots into the Bot Session of the bot again
func (v *Verbs) unpausing(c *call) (string, error) {
	word, err := c.One("Name the bot whose loop guard to lift.")
	if err != nil {
		return "", err
	}
	bot, paused, err := v.Unpause(c.ctx, c.from, word)
	if err != nil {
		return "", err
	}
	if !paused {
		return "The loop guard of @" + bot.Handle + " holds no pause.", nil
	}
	return "@" + bot.Handle + " takes the messages of other bots again.", nil
}
