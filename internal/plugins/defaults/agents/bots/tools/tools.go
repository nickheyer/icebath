package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	botsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/roster"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Toolset identifier for bot messaging tools
const toolset = "bots"

// Implements the message_agent tool available inside Bot Sessions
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
		About:   "Message other bots and receive their replies here later",
		Group:   "Bots",
		Icon:    tools.IconAgent,
		Subject: "target",
		Schema: tools.Schema("Send a message to ANOTHER bot (a teammate) on this icebath, on one of this profile's peers, or on another "+
			"machine your relaying client connects. This is FIRE-AND-FORGET and asynchronous, like texting: it checks the target against "+
			"the live roster, delivers your message into that bot's own Bot Session prefixed with your name, and returns immediately with "+
			"an acknowledgement, status queued and a delivery_id. That is a handoff, not a reply. It does NOT return the reply, and you "+
			"must not wait or poll for one: send it and finish your reply. The bot's answer arrives in this session later in a separate "+
			"message that starts with \"Reply from 🤖\", or you get a note saying who never answered and why. Relay it to the user then. "+
			"COMPOSE the message yourself: write what YOU want to say to that bot, lead with the point and include the concrete ask or "+
			"result. Never paste the user's words verbatim: paraphrase the actionable substance, and keep private content of a one-to-one "+
			"chat private. Message one clearly relevant teammate when it genuinely helps the user's goal. Do not fan out to several unless "+
			"the user explicitly asked. Pick the recipient from the teammate roster in your system prompt (names and roles). Never use this "+
			"to answer a message a teammate sent you: your reply is delivered automatically. To withdraw a request you sent, pass its "+
			"delivery_id as cancel.", []string{"target"}, map[string]any{
			"target": tools.Property("string", fmt.Sprintf("Who to message: a teammate's handle from your roster, such as 'researcher' or "+
				"'icebath' for the default profile's bot, '<peer>/<handle>' for a peer bot, a bare '<peer>' for that peer's default bot, or "+
				"'<handle>@<connection>' when a handle exists on several machines. Up to %d comma-separated names fan out and come back as "+
				"one combined reply.", mail.FanMost)),
			"message": tools.Property("string", fmt.Sprintf("The message YOU composed for that bot, %d characters at most including "+
				"constraints and expecting. Do not include the 'Message from ...' line: it is added automatically.", mail.MaxMessage)),
			"constraints":   tools.Property("string", "Limits their answer must respect, such as scope, length, or format."),
			"expecting":     tools.Property("string", "What you need back from them, shown to them as the reply they owe you."),
			"expects_reply": tools.Property("boolean", "false sends a notification only: no reply comes back and nothing wakes you."),
			"cancel": tools.Property("string", "A delivery_id from one of your own acknowledgements: withdraw that queued request or stop "+
				"the reply it started."),
		}),
		Handler: tools.Bind(r.send),
		Returns: botReturns(),
		Check: func(env *tools.Env) bool {
			if env.Config == nil || !env.Config.GetBool(botsconfig.Chat) || !env.Config.GetBool(botsconfig.Teammates) {
				return false
			}
			_, ok := r.bots.Here(env.Config.Profile())
			return ok
		},
		Lacks: func(*tools.Env) string {
			return "Available in a bot's Bot Session when the setting " + botsconfig.Teammates + " is on. Turn it on with /settings " +
				botsconfig.Teammates + "."
		},
		Effect: tools.Mutates,
		// Preserve the full JSON delivery acknowledgement in transcripts
		Preview: tools.Preview{Whole: true},
	}}
}

type input struct {
	Target      string `json:"target"`
	Message     string `json:"message"`
	Constraints string `json:"constraints"`
	Expecting   string `json:"expecting"`
	// Models send a boolean or its string spelling.
	ExpectsReply any    `json:"expects_reply"`
	Cancel       string `json:"cancel"`
}

// Formats a JSON error response for the tool, optionally including valid teammate and peer lists.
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

// wantsReply reads expects_reply as models send it: false, "false", 0, or "no" turn replies off, anything else keeps them.
func wantsReply(value any) bool {
	if value == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(value))) {
	case "false", "0", "no":
		return false
	}
	return true
}

// envelope returns the request as the teammate reads it: the message, then its constraints and the reply the sender needs, each on its
// own labelled line.
func envelope(in input) string {
	body := strings.TrimSpace(in.Message)
	var typed []string
	if constraints := strings.TrimSpace(in.Constraints); constraints != "" {
		typed = append(typed, "Constraints: "+constraints)
	}
	if expecting := strings.TrimSpace(in.Expecting); expecting != "" {
		typed = append(typed, "Reply needed: "+expecting)
	}
	if len(typed) == 0 {
		return body
	}
	return body + "\n\n" + strings.Join(typed, "\n")
}

// named is one recipient a message_agent call names, resolved against the roster.
type named struct {
	raw string
	bot roster.Bot
	err error
}

// key returns the author ID a reply from bot would carry here, which keys the exchange chain.
func key(bot roster.Bot) string {
	switch {
	case bot.Peer != "":
		return tools.BotID(bot.There, bot.Peer)
	case bot.Link != "":
		return tools.BotID(bot.There, bot.Link)
	}
	return tools.BotID(bot.Profile, "")
}

// destination returns the author ID a reply from the bot d was sent to would carry here, matching key.
func destination(d mail.Delivery) string {
	switch {
	case d.Peer != "":
		return tools.BotID(d.Bot, d.Peer)
	case d.Link != "":
		return tools.BotID(d.Bot, d.Link)
	}
	return tools.BotID(d.Target, "")
}

// origin returns the author ID the turn d starts carries for its sender, matching key for the bot that sent it.
func origin(d mail.Delivery) string {
	switch {
	case d.Author.Kind == mail.FromBot && d.Author.Profile != "":
		return tools.BotID(d.Author.Profile, "")
	case d.Author.Kind == mail.FromPeer && d.Author.Via != "":
		return tools.BotID(d.Author.Handle, d.Author.Via)
	case d.Author.Kind == mail.FromPeer && d.Author.Origin != "":
		return tools.BotID(d.Author.Handle, d.Author.Origin)
	}
	return ""
}

// asker returns the author ID of the bot whose message the running reply answers when that bot expects the reply, or empty. The final
// reply already goes back to that bot, so a message to it from this reply would reach it twice.
func (r registrant) asker(ctx context.Context, me roster.Bot, author tools.Author) string {
	if !author.Bot || author.ID == "" {
		return ""
	}
	d, ok, err := r.relay.Answering(ctx, me.Profile)
	if err != nil || !ok || d.Category != mail.Message || strings.Contains(d.Message, roster.NoReply) ||
		!strings.EqualFold(origin(d), author.ID) {
		return ""
	}
	return author.ID
}

// resolve resolves one name the way delivery reaches it: a bare name that addresses the caller's own bot here reaches a bot of that name a
// relaying client connects instead, when one answers to it.
func (r registrant) resolve(ctx context.Context, cfg *config.Config, me roster.Bot, name string) (roster.Bot, error) {
	bot, err := r.bots.Resolve(ctx, cfg, name)
	if err != nil || bot.Peer != "" || bot.Link != "" || bot.Profile != me.Profile {
		return bot, err
	}
	if other, lerr := r.bots.Elsewhere(ctx, cfg, name); !errors.Is(lerr, roster.ErrNoBot) {
		return other, lerr
	}
	return bot, nil
}

// split returns the recipients target names: one name, or a comma-separated list deduplicated by the bot each name reaches. A name that
// itself contains a comma still resolves whole.
func (r registrant) split(ctx context.Context, cfg *config.Config, me roster.Bot, target string) []named {
	raw := strings.TrimPrefix(strings.TrimSpace(target), "@")
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, ",") {
		bot, err := r.resolve(ctx, cfg, me, raw)
		return []named{{raw: raw, bot: bot, err: err}}
	}
	if bot, err := r.resolve(ctx, cfg, me, raw); err == nil {
		return []named{{raw: raw, bot: bot}}
	}
	var out []named
	seen := map[string]bool{}
	for part := range strings.SplitSeq(raw, ",") {
		name := strings.TrimPrefix(strings.TrimSpace(part), "@")
		if name == "" {
			continue
		}
		bot, err := r.resolve(ctx, cfg, me, name)
		dest := "unresolved:" + strings.ToLower(name)
		if err == nil {
			dest = key(bot)
		}
		if seen[dest] {
			continue
		}
		seen[dest] = true
		out = append(out, named{raw: name, bot: bot, err: err})
	}
	return out
}

// Validates and enqueues a message from the active Bot Session to one or more local, peer, or relayed bots, or withdraws one of the
// caller's own requests.
func (r registrant) send(ctx context.Context, call *tools.Call, in input) (string, error) {
	cfg := call.Env.Config
	me, ok := r.bots.Here(cfg.Profile())
	if !ok || !cfg.GetBool(botsconfig.Chat) {
		return refused(roster.Tool+" is only available in a bot's Bot Session, and this session is not one. Do not retry.", "not_bot_chat",
			nil, nil), nil
	}
	// Only the active Bot Session holding the title can send, not cloned or archived sessions
	if chat, err := r.relay.Chat(ctx, cfg.Profile(), false); err == nil && (chat == nil || chat.GetId() != call.SessionID) {
		return refused(roster.Tool+" is only available in a bot's Bot Session, and this session is not one. Do not retry.", "not_bot_chat",
			nil, nil), nil
	}
	if strings.TrimSpace(in.Cancel) != "" {
		return r.cancel(ctx, cfg, me, in)
	}
	body := envelope(in)
	switch n := utf8.RuneCountInString(body); {
	case strings.TrimSpace(in.Message) == "":
		return refused("message is required: compose what you want to say to that bot.", "invalid", nil, nil), nil
	case n > mail.MaxMessage:
		return refused(fmt.Sprintf("message too long (%d characters > %d). Send the essentials, and share large content as a file path "+
			"instead.", n, mail.MaxMessage), "invalid", nil, nil), nil
	}
	mates, peers, err := r.lists(ctx, cfg, me)
	if err != nil {
		return "", err
	}
	targets := r.split(ctx, cfg, me, in.Target)
	asker := r.asker(ctx, me, call.Env.Author)
	switch {
	case len(targets) == 0:
		return refused("target is required.", "invalid", mates, peers), nil
	case len(targets) > mail.FanMost:
		return refused(fmt.Sprintf("Too many targets (%d > %d). Message the ones the task needs.", len(targets), mail.FanMost), "invalid",
			nil, nil), nil
	}
	if len(targets) == 1 {
		target := targets[0]
		if why, reason := r.unusable(target, me, asker); why != "" {
			if reason == mail.NoBot {
				return refused(why, reason, mates, peers), nil
			}
			return refused(why, reason, nil, nil), nil
		}
	}
	chains := r.relay.Chains()
	guard := mail.ChainGuardOf(cfg)
	// Replies to system notices continue the exchange chain rather than resetting it like user messages
	if call.Env.Notice {
		if err := chains.Woke(ctx, me.Profile, hooks.TurnOf(ctx).ID, guard); err != nil {
			return refused(strs.Full(err.Error())+" The message was NOT sent, so it is safe to send it again.", "not_sent", nil, nil), nil
		}
	}
	var keys []string
	for _, target := range targets {
		if why, _ := r.unusable(target, me, asker); why == "" {
			keys = append(keys, key(target.bot))
		}
	}
	admission, err := chains.Admit(ctx, me.Profile, keys, body, hooks.TurnOf(ctx).ID, call.Env.Author, guard)
	if err != nil {
		return refused(strs.Full(err.Error())+" The message was NOT sent, so it is safe to send it again.", "not_sent", nil, nil), nil
	}
	if admission.Refusal != "" {
		return refused(admission.Refusal, "exchange_limit", nil, nil), nil
	}
	reply := wantsReply(in.ExpectsReply)
	from := mail.Author{Kind: mail.FromBot, Profile: me.Profile, Handle: me.Handle, Name: me.Name, Session: call.SessionID,
		Hops: admission.Hops()}
	if len(targets) == 1 {
		target := targets[0]
		if why, ok := admission.Refused[key(target.bot)]; ok {
			return refused(why, "exchange_refused", nil, nil), nil
		}
		quiet := !reply || admission.Quiet[key(target.bot)]
		return tools.JSON(r.deliver(ctx, chains, admission, from, target, body, quiet, "")), nil
	}
	return tools.JSON(r.fanOut(ctx, chains, admission, from, me, asker, call.SessionID, targets, body, reply)), nil
}

// lists returns the handles of local teammates and relayed bots, and the profile's peers, for refusal hints.
func (r registrant) lists(ctx context.Context, cfg *config.Config, me roster.Bot) ([]string, []string, error) {
	local, err := r.bots.Local()
	if err != nil {
		return nil, nil, err
	}
	mates := []string{}
	for _, bot := range local {
		if bot.Profile != me.Profile {
			mates = append(mates, bot.Handle)
		}
	}
	if linked, err := r.bots.Linked(ctx, cfg); err == nil {
		for _, bot := range linked {
			mates = append(mates, bot.Handle)
		}
	}
	peers := r.bots.Peers(cfg)
	if peers == nil {
		peers = []string{}
	}
	return mates, peers, nil
}

// unusable returns why a resolved recipient cannot be messaged and its reason code, or empty when it can. asker is the author ID of the
// bot whose message the running reply answers: a local asker hears that reply without a message, while a peer or relayed asker is
// messaged under the exchange rules (Replies need answers).
func (r registrant) unusable(target named, me roster.Bot, asker string) (string, string) {
	switch {
	case errors.Is(target.err, roster.ErrNoBot):
		return fmt.Sprintf("No teammate named %s on this icebath, on this profile's peers, or on your relaying client's other connections. "+
			"Pick a name from the roster (roles are listed in your system prompt).", strs.Typed(target.raw)), mail.NoBot
	case target.err != nil:
		return strs.Full(target.err.Error()), mail.NoBot
	case target.bot.Peer == "" && target.bot.Link == "" && target.bot.Profile == me.Profile:
		return "You cannot message yourself. Pick a teammate from the roster.", "self"
	case asker != "" && target.bot.Peer == "" && target.bot.Link == "" && strings.EqualFold(key(target.bot), asker):
		return fmt.Sprintf("@%s messaged you in this reply, and your final reply already goes back to it: put your answer in your reply "+
			"instead of messaging it. Do not retry.", target.bot.Handle), "reply_in_final"
	}
	return "", ""
}

// blocked returns plain words for a live state that holds a bot's reply until its own user acts or it starts replies again, or "" for
// any other state.
func blocked(state string) string {
	switch state {
	case relay.WaitingApproval:
		return "is waiting for its user to approve a command in its own Bot Session"
	case relay.WaitingClarify:
		return "is waiting for its user to answer a question in its own Bot Session"
	case relay.Paused:
		return "is not starting new replies right now"
	}
	return ""
}

// deliver sends body to one resolved recipient and returns its acknowledgement. quiet marks the message no-reply; fan joins it to a
// fan-out group answered together.
func (r registrant) deliver(ctx context.Context, chains mail.Chains, admission mail.Admission, from mail.Author, target named, body string,
	quiet bool, fan string) map[string]any {
	bot, chain := target.bot, key(target.bot)
	to := "@" + bot.Handle
	message := body
	if quiet && !strings.Contains(message, roster.NoReply) {
		message = roster.NoReply + " " + body
	}
	quiet = strings.Contains(message, roster.NoReply)
	release := func() {
		if err := chains.Release(context.WithoutCancel(ctx), admission, chain); err != nil {
			log.Warn().Str("to", chain).Err(err).Msg("Could not release unsent bot message from exchange chain")
		}
	}
	if n := utf8.RuneCountInString(message); n > mail.MaxMessage {
		release()
		return map[string]any{"to": to, "status": mail.Failed, "reason": "invalid", "error": fmt.Sprintf("message too long (%d characters "+
			"with %s > %d). Send the essentials, and share large content as a file path instead.", n, roster.NoReply, mail.MaxMessage)}
	}
	m := relay.Compose(from, bot, message)
	if !quiet {
		m.Fan = fan
	}
	sent, _, err := r.relay.Send(ctx, m)
	if offline, ok := errors.AsType[*relay.Offline](err); ok {
		release()
		return map[string]any{"to": to, "status": mail.Failed, "reason": mail.Offline, "error": offline.Error()}
	}
	if err != nil {
		release()
		return map[string]any{"to": to, "status": mail.Failed, "reason": "not_sent", "error": strs.Full(err.Error()) +
			" The message was NOT sent, so it is safe to send it again."}
	}
	ack := map[string]any{"to": to, "status": sent.Status, "delivery_id": sent.ID}
	if sent.Status == mail.Refused {
		release()
		if sent.Fan != "" {
			if err := r.relay.Unfan(context.WithoutCancel(ctx), sent.ID); err != nil {
				log.Warn().Str("delivery", sent.ID).Err(err).Msg("Could not take a refused bot message out of its fan-out group")
			}
		}
		ack["reason"], ack["error"] = sent.Reason, sent.Error+" The message was NOT sent, so it is safe to send it again later."
		return ack
	}
	state := r.relay.StateOf(ctx, sent)
	if state != "" {
		ack["target_state"] = state
	}
	var detail []string
	switch {
	case quiet:
		ack["expects_reply"] = false
		detail = append(detail, "Sent to "+to+" with no reply expected: nothing will be returned or wake you for it. Do NOT wait, poll, "+
			"or resend. Finish your reply now.")
	case fan == "":
		detail = append(detail, "Message queued for "+to+": this acknowledges the handoff, not a reply. Do NOT wait, poll, or resend. "+
			"Finish your reply now. The bot's answer will arrive in this session as a separate message, or you will receive a note saying "+
			"it never answered and why (report that if it happens, because the message was NOT answered).")
	}
	if why := blocked(state); why != "" {
		// A teammate parked on its own user answers only after that user acts, which the sender's user should hear now.
		if quiet {
			detail = append(detail, to+" "+why+", so it reads your message only after that.")
		} else {
			detail = append(detail, to+" "+why+", so its reply comes only after that: tell your user now.")
		}
	}
	if len(detail) > 0 {
		ack["detail"] = strings.Join(detail, " ")
	}
	return ack
}

// fanOut sends body to several recipients. With a reply expected, the ones that may answer join one fan-out group whose combined reply
// wakes the sender once, after every member settles or the group hits its bound.
func (r registrant) fanOut(ctx context.Context, chains mail.Chains, admission mail.Admission, from mail.Author, me roster.Bot, asker,
	session string, targets []named, body string, reply bool) map[string]any {
	acks := make([]map[string]any, 0, len(targets))
	var normal []named
	for _, target := range targets {
		if why, reason := r.unusable(target, me, asker); why != "" {
			acks = append(acks, map[string]any{"to": "@" + target.raw, "status": mail.Failed, "reason": reason, "error": why})
			continue
		}
		chain := key(target.bot)
		if why, ok := admission.Refused[chain]; ok {
			acks = append(acks, map[string]any{"to": "@" + target.bot.Handle, "status": mail.Failed, "reason": "exchange_refused", "error": why})
			continue
		}
		if !reply || admission.Quiet[chain] {
			acks = append(acks, r.deliver(ctx, chains, admission, from, target, body, true, ""))
			continue
		}
		normal = append(normal, target)
	}
	fan := ""
	if len(normal) > 0 {
		fan = mail.NewID()
		if err := r.relay.Fan(ctx, fan, me.Profile, session); err != nil {
			log.Warn().Err(err).Msg("Could not open bot fan-out group; replies will arrive one by one")
			fan = ""
		}
	}
	joined := 0
	for _, target := range normal {
		ack := r.deliver(ctx, chains, admission, from, target, body, false, fan)
		if _, failed := ack["error"]; !failed {
			joined++
		}
		acks = append(acks, ack)
	}
	if fan != "" {
		if err := r.relay.Seal(ctx, fan); err != nil {
			log.Warn().Str("fan", fan).Err(err).Msg("Could not seal bot fan-out group; it is answered when its wait ends")
		}
	}
	sent := 0
	for _, ack := range acks {
		if _, failed := ack["error"]; !failed {
			sent++
		}
	}
	answer := map[string]any{"status": mail.Queued, "fan_out": acks}
	switch {
	case sent == 0:
		answer["status"] = mail.Failed
		answer["detail"] = "Nothing was sent. Fix the errors listed for each teammate before sending again."
	case joined > 0 && fan != "":
		answer["fan"] = fan
		answer["detail"] = fmt.Sprintf("One combined reply carries every answer, or why a teammate never answered, once all %s settle "+
			"or reach the %s wait. Do NOT wait, poll, or resend. Finish your reply now. Do not resend to a teammate whose entry has no "+
			"error.", strs.Count(joined, "teammate"), strs.Span(mail.FanWait))
	case joined > 0:
		answer["detail"] = "Each teammate's answer arrives in this session as its own message. Do NOT wait, poll, or resend. Finish your " +
			"reply now."
	default:
		answer["detail"] = "Nothing to wait for. Do not resend to a teammate whose entry has no error."
	}
	return answer
}

// cancel withdraws one of the caller's own queued requests, or stops the reply it started.
func (r registrant) cancel(ctx context.Context, cfg *config.Config, me roster.Bot, in input) (string, error) {
	id := strings.ToLower(strings.TrimSpace(in.Cancel))
	if !mail.Shaped(id) {
		return refused("cancel takes the delivery_id from one of your own "+roster.Tool+" acknowledgements. Do not retry.", "invalid", nil,
			nil), nil
	}
	d, err := r.relay.Delivery(ctx, id)
	switch {
	case errors.Is(err, mail.ErrNoDelivery), err == nil && (d.Author.Kind != mail.FromBot || d.Category != mail.Message):
		return refused("No request with that delivery_id was sent by a bot on this icebath. Do not retry.", "not_found", nil, nil), nil
	case err != nil:
		return refused(strs.Full(err.Error())+" Nothing was cancelled.", "not_found", nil, nil), nil
	case d.Author.Profile != me.Profile:
		return refused("Only the bot that sent a request can cancel it. Do not retry.", "not_author", nil, nil), nil
	}
	if target := strings.TrimSpace(in.Target); target != "" {
		if bot, err := r.resolve(ctx, cfg, me, target); err == nil && !strings.EqualFold(key(bot), destination(d)) {
			return refused(fmt.Sprintf("That delivery_id was sent to @%s, not %s. Do not retry.", d.To(), strs.Typed(target)), "not_found",
				nil, nil), nil
		}
	}
	if mail.Ended(d.Status) {
		return tools.JSON(map[string]any{"status": d.Status, "delivery_id": id, "detail": "That request already finished, so there is " +
			"nothing to cancel."}), nil
	}
	done, err := r.relay.Cancel(ctx, id, "@"+me.Handle+" withdrew the request.")
	if err != nil {
		return refused("Cancel failed: "+strs.Full(err.Error()), "not_cancelled", nil, nil), nil
	}
	switch {
	case done.Status == mail.Cancelled:
		return tools.JSON(map[string]any{"status": mail.Cancelled, "delivery_id": id, "detail": "Withdrawn before it ran: it will not run."}),
			nil
	case mail.Ended(done.Status):
		return tools.JSON(map[string]any{"status": done.Status, "delivery_id": id, "detail": "That request already finished, so there is " +
			"nothing to cancel."}), nil
	}
	return tools.JSON(map[string]any{"status": "stopping", "delivery_id": id, "detail": "Its reply was running and was told to stop. You " +
		"will hear how it ended."}), nil
}

// botReturns is the shape of a bots result: the acknowledgement of a message to one bot, the acknowledgements of a message to several
// (fan_out), what cancelling a request did, or why nothing was sent with the names that can be messaged.
func botReturns() map[string]any {
	texts := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	acked := func() map[string]any {
		return map[string]any{
			"to": tools.Property("string", "Bot the message went to."),
			"status": tools.Property("string", "State of the request: queued, running, settled, failed, cancelled, refused, ambiguous "+
				"or stopping."),
			"delivery_id":   tools.Property("string", "ID of the request, which cancel takes."),
			"target_state":  tools.Property("string", "State of the bot the message went to."),
			"expects_reply": tools.Property("boolean", "False when no reply comes back."),
			"detail":        tools.Property("string", "What happens next."),
			"reason":        tools.Property("string", "Code of why the message was not sent, such as offline or not_sent."),
			"error":         tools.Property("string", "Why the message was not sent."),
		}
	}
	properties := acked()
	properties["fan_out"] = map[string]any{"type": "array", "items": tools.Returned("", []string{"to", "status"}, acked()),
		"description": "One acknowledgement for each bot of a message to several."}
	properties["fan"] = tools.Property("string", "ID of the group whose one combined reply carries every answer.")
	properties["teammates"], properties["peers"] = texts, texts
	return tools.Returned("", nil, properties)
}
