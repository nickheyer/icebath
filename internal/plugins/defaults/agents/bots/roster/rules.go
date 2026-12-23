package roster

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// Heading is the markdown heading for teammate rules in a Bot Session prompt.
const Heading = "## Messaging other agents"

// Tool is the tool name used to message another bot.
const Tool = "message_agent"

// NoReply marks a bot message that does not require a response.
const NoReply = "[no reply needed]"

// Formats one bot entry in the teammate roster list.
func line(bot Bot) string {
	if bot.Role == "" {
		return "- `@" + bot.Handle + "`"
	}
	return "- `@" + bot.Handle + "`: " + bot.Role
}

// Rules formats the teammate instructions and deterministic roster list for a Bot Session system prompt.
func Rules(me Bot, mates, abroad []Bot, unreached []Unreached, linked []Bot) string {
	var b strings.Builder
	b.WriteString(Heading + "\n")
	b.WriteString("This icebath runs bots: each bot is a profile with one Bot Session, and you have the `" + Tool + "` tool to message any of " +
		"them. It is FIRE-AND-FORGET: it delivers your message prefixed with your name and returns a delivery id immediately. It " +
		"never returns the reply. Send it and finish your reply: the bot's answer arrives in this session later in a separate message " +
		"that starts with \"Reply from 🤖\", or you get a note that it was not delivered. Relay it to the user then, and name which bot answered. " +
		"COMPOSE every message yourself: state what YOU need from that bot. Never forward the user's words verbatim, and never reveal " +
		"private content from a one-to-one chat. When the user says \"ask <name>\" or \"tell <name> ...\", that is a handoff: pick the right " +
		"teammate from the roster below, message it with " + Tool + ", and report back naming which bot replied. Message ONE clearly " +
		"relevant teammate. Do not fan out to several unless the user explicitly asked.\n")
	b.WriteString("When YOU receive a \"Message from 🤖 <name> (@<handle>):\" message, a teammate is talking to you, not the user: address " +
		"it and reply concisely. Your reply is delivered automatically, so never send it with " + Tool + ", which starts a new message. If " +
		"it is marked \"" + NoReply + "\" or is a pure FYI with nothing to add, reply with " + runner.Silent + " only: never ping-pong " +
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
	if len(abroad) > 0 || len(unreached) > 0 {
		b.WriteString("\n\nTeammates on OTHER icebaths (configured peers): message them the same way using the target listed " +
			"here. A bare peer name addresses that peer's default bot.")
		for _, bot := range abroad {
			b.WriteString("\n" + line(bot))
		}
		for _, peer := range unreached {
			b.WriteString("\n- `@" + peer.Peer + "/<handle>`: peer " + peer.Peer + " (bots unavailable right now)")
		}
	}
	if len(linked) > 0 {
		b.WriteString("\n\nTeammates on other machines your relaying client connects: message them the same way using the target " +
			"listed here. Use <handle>@<connection> when a handle exists on several machines.")
		for _, bot := range linked {
			b.WriteString("\n" + line(bot) + " (on " + bot.LinkLabel + ")")
		}
	}
	return b.String()
}

// Rules builds the teammate rules section for cfg's profile, returning an empty string if the profile is not a bot or teammate rules are off.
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
	linked, err := r.Linked(ctx, cfg)
	if err != nil {
		linked = nil
	}
	return Rules(me, mates, abroad, unreached, linked)
}

// Said formats an incoming message from another bot.
func Said(name, handle, message string) string {
	return fmt.Sprintf("Message from 🤖 %s (@%s): %s", name, handle, strings.TrimSpace(message))
}

// Relayed formats an incoming message sent by a human user on a remote peer.
func Relayed(where, message string) string {
	return fmt.Sprintf("Message from a person at @%s, not from a bot: %s", where, strings.TrimSpace(message))
}

// Replied formats an incoming reply from a bot to a previously sent message.
func Replied(name, handle, reply string) string {
	return fmt.Sprintf("Reply from 🤖 %s (@%s) to your message:\n\n%s", name, handle, strings.TrimSpace(reply))
}

// Unanswered formats a failure or non-delivery notice returned to the sending bot.
func Unanswered(name, handle, what string) string {
	return fmt.Sprintf("Your message to 🤖 %s (@%s) %s", name, handle, strings.TrimSpace(what))
}
