package roster

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// Heading of the teammate rules in the prompt of a Bot Session
const Heading = "## Messaging other agents"

// Name of the tool a bot messages another with
const Tool = "message_agent"

// Mark that leads a message a bot sends as needing no answer, read by the bot that receives it and by its chain
const NoReply = "[no reply needed]"

// Line of the roster for a bot: its handle, then its role when it has one
func line(bot Bot) string {
	if bot.Role == "" {
		return "- `@" + bot.Handle + "`"
	}
	return "- `@" + bot.Handle + "` — " + bot.Role
}

// The teammate rules of the Bot Session of the bot: what the tool does and how to use it, how to answer a teammate, who the bot is, and its
// teammates on this icebath and on the peers of its profile, with the peers whose bots could not be read named apart. The same roster gives
// the same text, so a prompt kept holds it as long as the roster stands
func Rules(me Bot, mates, abroad []Bot, unreached []Unreached) string {
	var b strings.Builder
	b.WriteString(Heading + "\n")
	b.WriteString("This icebath runs bots: each bot is a profile with one Bot Session, and you have the `" + Tool + "` tool to message any of " +
		"them. It is FIRE-AND-FORGET: it delivers your message prefixed with your name and returns a delivery id immediately. It " +
		"never returns the reply. Send it and finish your reply: the bot's answer arrives in this session later in a separate message " +
		"that starts with \"Reply from 🤖\", or you get a note that it was not delivered. Relay it to the user then, and say which bot answered. " +
		"COMPOSE every message yourself: say what YOU need from that bot. Never forward the user's words verbatim, and never reveal " +
		"private content of a one-to-one chat. When the user says \"ask <name>\" or \"tell <name> ...\", that is a handoff: pick the right " +
		"teammate from the roster below, message it with " + Tool + ", and report back naming which bot replied. Message ONE clearly " +
		"relevant teammate. Don't fan out to several unless the user explicitly asked.\n")
	b.WriteString("When YOU receive a \"Message from 🤖 <name> (@<handle>):\" message, a teammate is talking to you, not the user: address " +
		"it and reply concisely. Your reply is delivered to it automatically, so never send it with " + Tool + ", which starts a new message. If " +
		"it is marked \"" + NoReply + "\" or is a pure FYI with nothing to add, reply with " + runner.Silent + " alone: never ping-pong " +
		"acknowledgements.\n")
	b.WriteString("You are `@" + me.Handle + "`. Your teammates (live roster, roles from their profiles):\n")
	if len(mates) == 0 {
		b.WriteString("- (no teammates yet)")
	}
	for i, mate := range mates {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(line(mate))
	}
	if len(abroad) == 0 && len(unreached) == 0 {
		return b.String()
	}
	b.WriteString("\n\nTeammates on OTHER icebaths, which are this profile's peers: message them the same way, with the target as written " +
		"here. A bare peer name addresses that peer's default bot.")
	for _, bot := range abroad {
		b.WriteString("\n" + line(bot))
	}
	for _, peer := range unreached {
		b.WriteString("\n- `@" + peer.Peer + "/<handle>` — the peer " + peer.Peer + ", whose bots could not be read now")
	}
	return b.String()
}

// The teammate rules of the Bot Session of the profile of the settings, with its teammates as they stand. Empty when the profile is no bot,
// its teammate rules are off, or the profiles can't be listed
func (r *Roster) Rules(ctx context.Context, cfg *config.Config) string {
	me, ok := r.Here(cfg.Profile())
	if !ok || !cfg.GetBool(botsconfig.Teammates) {
		return ""
	}
	local, err := r.Local()
	if err != nil {
		return ""
	}
	mates := slices.DeleteFunc(local, func(bot Bot) bool { return bot.Profile == me.Profile })
	abroad, unreached := r.Abroad(ctx, cfg)
	return Rules(me, mates, abroad, unreached)
}

// What a bot is sent of a message of another bot: the message under the name and handle of the one that sent it, which the bot replies to
func Said(name, handle, message string) string {
	return fmt.Sprintf("Message from 🤖 %s (@%s): %s", name, handle, strings.TrimSpace(message))
}

// What a bot is sent of a message a person of another icebath wrote it, under where it came from: the peer and the profile written on
func Relayed(where, message string) string {
	return fmt.Sprintf("Message from a person at @%s, not from a bot: %s", where, strings.TrimSpace(message))
}

// What a bot that sent a message is sent of the reply to it, under the name and handle of the bot that answered
func Replied(name, handle, reply string) string {
	return fmt.Sprintf("Reply from 🤖 %s (@%s) to your message:\n\n%s", name, handle, strings.TrimSpace(reply))
}

// What a bot that sent a message is told of what kept it from being answered, in a sentence after the name and handle of the bot it went to
func Unanswered(name, handle, what string) string {
	return fmt.Sprintf("Your message to 🤖 %s (@%s) %s", name, handle, strings.TrimSpace(what))
}
