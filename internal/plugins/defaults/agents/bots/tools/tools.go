package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/hooks"
	botsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Toolset of the message tool
const toolset = "bots"

// The tool a bot messages another bot with, from its Bot Session alone
type registrant struct {
	relay *relay.Relay
	bots  *roster.Roster
}

func Register(registry *tools.Registry, messages *relay.Relay, bots *roster.Roster) {
	registry.Register(registrant{relay: messages, bots: bots})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    roster.Tool,
		Toolset: toolset,
		Title:   "Message a bot",
		About:   "Message another bot and receive its reply here later",
		Group:   "Bots",
		Icon:    tools.IconAgent,
		Subject: "target",
		Schema: tools.Schema("Send a message to ANOTHER bot (a teammate) on this icebath, or to a bot on one of this profile's peers. This is "+
			"FIRE-AND-FORGET and asynchronous, like texting: it checks the target against the live roster, delivers your message into "+
			"that bot's own Bot Session prefixed with your name, and returns immediately with an acknowledgement, status queued and a "+
			"delivery_id. It does NOT return the reply, and you must not wait or poll for one: send it and finish your reply. The "+
			"bot's answer arrives in this session later in a separate message that starts with \"Reply from 🤖\", or you get a note that it "+
			"was not delivered. Relay it to the user then. COMPOSE the message yourself: write what YOU want to say to that bot, lead "+
			"with the point and include the concrete ask or result. Never paste the user's words verbatim: paraphrase the actionable "+
			"substance, and keep private content of a one-to-one chat private. Message one clearly relevant teammate when it genuinely "+
			"helps the user's goal. Don't fan out to several unless the user explicitly asked. Pick the recipient from the teammate "+
			"roster in your system prompt (names and roles). Never use this to answer a message a teammate sent you: your reply is "+
			"delivered automatically.", []string{"target", "message"}, map[string]any{
			"target": tools.Property("string", "Who to message: a teammate's handle from your roster, such as 'researcher' or "+
				"'icebath' for the default profile's bot, '<peer>/<handle>' for a peer bot, or a bare '<peer>' for that peer's "+
				"default bot."),
			"message": tools.Property("string", fmt.Sprintf("The message YOU composed for that bot, %d characters at most. Do not include "+
				"the 'Message from ...' line: it is added automatically.", mail.MaxMessage)),
		}),
		Handler: tools.Bind(r.send),
		Check: func(env *tools.Env) bool {
			if env.Config == nil || !env.Config.GetBool(botsconfig.Chat) || !env.Config.GetBool(botsconfig.Teammates) {
				return false
			}
			_, ok := r.bots.Here(env.Config.Profile())
			return ok
		},
		Lacks: func(*tools.Env) string {
			return "It is available in a bot's Bot Session when Teammate rules is on, under Bots in /settings."
		},
		Effect: tools.Mutates,
		// The answer is the record of a message handed to another bot, its delivery id and status, so it is never cut
		Preview: tools.Preview{Whole: true},
	}}
}

type input struct {
	Target  string `json:"target"`
	Message string `json:"message"`
}

// What the tool answers when it sent nothing, with the reason in a word, and the teammates and peers to pick from when the target was
// the trouble
func refused(why, reason string, mates, peers []string) string {
	answer := map[string]any{"error": why, "reason": reason}
	if mates != nil {
		answer["teammates"] = mates
	}
	if peers != nil {
		answer["peers"] = peers
	}
	return tools.JSON(answer)
}

// Delivers the message to the bot the target names, under the name and handle of the bot of this Bot Session, its answer to come back here
func (r registrant) send(ctx context.Context, call *tools.Call, in input) (string, error) {
	cfg := call.Env.Config
	me, ok := r.bots.Here(cfg.Profile())
	if !ok || !cfg.GetBool(botsconfig.Chat) {
		return refused(roster.Tool+" is only available in a bot's Bot Session, and this session is not one. Do not retry.", "not_bot_chat",
			nil, nil), nil
	}
	// Only the session that holds the Bot Session title speaks for the bot, whatever settings a clone or an archived one carries
	if chat, err := r.relay.Chat(ctx, cfg.Profile(), false); err == nil && (chat == nil || chat.GetId() != call.SessionID) {
		return refused(roster.Tool+" is only available in a bot's Bot Session, and this session is not one. Do not retry.", "not_bot_chat",
			nil, nil), nil
	}
	body := strings.TrimSpace(in.Message)
	switch n := utf8.RuneCountInString(body); {
	case body == "":
		return refused("message is required: compose what you want to say to that bot.", "invalid", nil, nil), nil
	case n > mail.MaxMessage:
		return refused(fmt.Sprintf("message too long (%d characters > %d). Send the essentials, and share large content as a file path "+
			"instead.", n, mail.MaxMessage), "invalid", nil, nil), nil
	}
	local, err := r.bots.Local()
	if err != nil {
		return "", err
	}
	var mates []string
	for _, bot := range local {
		if bot.Profile != me.Profile {
			mates = append(mates, bot.Handle)
		}
	}
	peers := r.bots.Peers(cfg)
	if mates == nil {
		mates = []string{}
	}
	if peers == nil {
		peers = []string{}
	}
	if strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(in.Target), "@")) == "" {
		return refused("target is required.", "invalid", mates, peers), nil
	}
	bot, err := r.bots.Resolve(ctx, cfg, in.Target)
	switch {
	case errors.Is(err, roster.ErrNoBot):
		return refused(fmt.Sprintf("No teammate named %s on this icebath or on this profile's peers. Pick a name from the roster "+
			"(roles are listed in your system prompt).", strs.Typed(in.Target)), mail.NoBot, mates, peers), nil
	case err != nil:
		return refused(strs.Full(err.Error()), mail.NoBot, mates, peers), nil
	case bot.Peer == "" && bot.Profile == me.Profile:
		return refused("You can't message yourself. Pick a teammate from the roster.", "self", nil, nil), nil
	}
	// The recipient by the author id a turn its message starts there carries
	key := tools.BotID(bot.Profile, "")
	if bot.Peer != "" {
		key = tools.BotID(bot.There, bot.Peer)
	}
	chains := r.relay.Chains()
	// A turn that answers a notice icebath sent itself goes on with the exchange rather than ending it as a person's message does
	if call.Env.Notice {
		if err := chains.Woke(ctx, me.Profile, hooks.TurnOf(ctx).ID, mail.ChainGuardOf(cfg)); err != nil {
			return refused(strs.Full(err.Error())+" The message was NOT sent, so it is safe to send it again.", "not_sent", nil, nil), nil
		}
	}
	admission, err := chains.Admit(ctx, me.Profile, []string{key}, body, hooks.TurnOf(ctx).ID, call.Env.Author, mail.ChainGuardOf(cfg))
	if err != nil {
		return refused(strs.Full(err.Error())+" The message was NOT sent, so it is safe to send it again.", "not_sent", nil, nil), nil
	}
	if admission.Refusal != "" {
		return refused(admission.Refusal, "exchange_limit", nil, nil), nil
	}
	if why, ok := admission.Refused[key]; ok {
		return refused(why, "exchange_refused", nil, nil), nil
	}
	message := body
	if admission.Quiet[key] && !strings.Contains(body, roster.NoReply) {
		message = roster.NoReply + " " + body
	}
	// The bot that receives a message marked as needing no answer sends nothing back, whoever marked it
	quiet := strings.Contains(message, roster.NoReply)
	release := func() {
		if err := chains.Release(context.WithoutCancel(ctx), admission, key); err != nil {
			log.Warn().Str("to", key).Err(err).Msg("A bot message that was not sent could not be taken back from its exchange")
		}
	}
	if n := utf8.RuneCountInString(message); n > mail.MaxMessage {
		release()
		return refused(fmt.Sprintf("message too long (%d characters with the %s mark > %d). Send the essentials, and share large "+
			"content as a file path instead.", n, roster.NoReply, mail.MaxMessage), "invalid", nil, nil), nil
	}
	from := mail.Author{Kind: mail.FromBot, Profile: me.Profile, Handle: me.Handle, Name: me.Name, Session: call.SessionID,
		Hops: admission.Hops()}
	sent, _, err := r.relay.Send(ctx, relay.Compose(from, bot, message))
	if err != nil {
		release()
		return refused(strs.Full(err.Error())+" The message was NOT sent, so it is safe to send it again.", "not_sent", nil, nil), nil
	}
	if sent.Status == mail.Refused {
		release()
		return tools.JSON(map[string]any{"status": sent.Status, "delivery_id": sent.ID, "to": "@" + bot.Handle, "reason": sent.Reason,
			"error": sent.Error + " The message was NOT sent, so it is safe to send it again later."}), nil
	}
	if quiet {
		return tools.JSON(map[string]any{"status": mail.Queued, "delivery_id": sent.ID, "to": "@" + bot.Handle, "expects_reply": false,
			"detail": "Sent to @" + bot.Handle + " as a message that needs no answer: no reply comes back and nothing will wake you for it. " +
				"Do NOT wait, poll or resend. Finish your reply now."}), nil
	}
	return tools.JSON(map[string]any{"status": mail.Queued, "delivery_id": sent.ID, "to": "@" + bot.Handle,
		"detail": "Message queued for @" + bot.Handle + ": this acknowledges the handoff, not a reply. Do NOT wait, poll or resend. Finish " +
			"your reply now. The bot's answer arrives in this session in a separate message, or you get a note that it was not delivered " +
			"(report that, because the message was NOT answered)."}), nil
}
