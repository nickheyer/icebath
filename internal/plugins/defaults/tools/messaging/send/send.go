// Package send holds the verbs that send to connected chat apps from outside a chat, shared by the messaging service and /send.
package send

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Why names what kept a send from going out, so a caller can answer with the matching status.
type Why int

const (
	// Unset means the target or message is missing or malformed.
	Unset Why = iota + 1
	// Away means a plugin runs the profile on another host.
	Away
	// Offline means the chat gateway is not running.
	Offline
	// Unknown means no connected chat app matches.
	Unknown
	// Failed means the chat app refused or could not be reached.
	Failed
)

// Refusal is a send failure with a complete sentence a person can read.
type Refusal struct {
	Why  Why
	Text string
}

func (r *Refusal) Error() string { return r.Text }

// Stopped returns the refusal for a gateway that is not running.
func Stopped() *Refusal {
	return &Refusal{Why: Offline, Text: "The chat gateway is not running, so nothing can be sent. Start the icebath server with a chat app set up."}
}

// AwayText returns why cfg's profile does not send from this host, or "" when it does. A profile a plugin runs elsewhere sends from
// there: sending here would message a chat app with credentials the other host wrote.
func AwayText(cfg *config.Config) string {
	return profile.RunsElsewhere(cfg)
}

// Ask is one message to send.
type Ask struct {
	// Target is "platform", "platform:#channel-name", "platform:chat_id" or "platform:chat_id:thread_id".
	Target string
	// Message is Markdown; MEDIA:/absolute/path lines send files.
	Message string
	// Subject is an optional first line put above the message.
	Subject string
	// Mentions are WhatsApp participants to mention natively, as phone numbers or participant IDs.
	Mentions []string
	// Session is the session the message is sent from, or "" outside a session.
	Session string
}

// barePhone matches a phone number written with an optional plus and any spaces, parentheses, dots or dashes, compiled on first use.
var barePhone = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\+?[0-9\s().-]+$`) })

// Mention returns the WhatsApp participant ID for a phone number or participant ID, or "" when value names no participant.
func Mention(value string) string {
	jid := strings.TrimSpace(value)
	if user, domain, ok := strings.Cut(jid, "@"); ok {
		user, _, _ = strings.Cut(user, ":")
		jid = user + "@" + domain
	} else if barePhone().MatchString(jid) {
		jid = strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, jid) + "@s.whatsapp.net"
	}
	user, domain, ok := strings.Cut(jid, "@")
	if !ok || user == "" || strings.Trim(user, "0123456789") != "" || domain != "s.whatsapp.net" && domain != "lid" {
		return ""
	}
	return jid
}

// Message sends ask as cfg's profile through host.
func Message(ctx context.Context, cfg *config.Config, host *gateway.Gateway, ask Ask) (gateway.Posted, error) {
	aim := strings.TrimSpace(ask.Target)
	if aim == "" {
		return gateway.Posted{}, &Refusal{Why: Unset, Text: "Give a target such as telegram, discord:#ops or slack:C0123ABCD. List them with Targets."}
	}
	text := ask.Message
	if strings.TrimSpace(text) == "" {
		return gateway.Posted{}, &Refusal{Why: Unset, Text: "The message is empty, so nothing was sent."}
	}
	if subject := strings.TrimSpace(ask.Subject); subject != "" {
		text = subject + "\n\n" + strings.TrimLeft(text, " \t\r\n")
	}
	platform, _, _ := strings.Cut(aim, ":")
	var mentions []string
	if len(ask.Mentions) > 0 {
		if !strings.EqualFold(strings.TrimSpace(platform), "whatsapp") {
			return gateway.Posted{}, &Refusal{Why: Unset, Text: "Mentions only work for WhatsApp targets."}
		}
		var bad []string
		for _, value := range ask.Mentions {
			if jid := Mention(value); jid != "" {
				mentions = append(mentions, jid)
			} else {
				bad = append(bad, value)
			}
		}
		if len(bad) > 0 {
			return gateway.Posted{}, &Refusal{Why: Unset, Text: "These mentions name no WhatsApp participant: " + strings.Join(bad, ", ") +
				". Use a phone number or a participant ID."}
		}
	}
	if host == nil {
		return gateway.Posted{}, Stopped()
	}
	if why := AwayText(cfg); why != "" {
		return gateway.Posted{}, &Refusal{Why: Away, Text: why}
	}
	posted, err := host.PostMentioning(ctx, cfg.Profile(), ask.Session, aim, text, mentions)
	if err != nil {
		if ctx.Err() != nil {
			return posted, ctx.Err()
		}
		return posted, &Refusal{Why: Failed, Text: "The message was not sent. " + strs.Full(err.Error())}
	}
	return posted, nil
}

// Places lists the destinations cfg's profile can send to through host, for platform only when it is set, and the chat apps set up
// for the profile, including ones with no discovered chats yet.
func Places(ctx context.Context, cfg *config.Config, host *gateway.Gateway, platform string) ([]gateway.Place, []string, error) {
	if host == nil {
		return nil, nil, Stopped()
	}
	// A profile a plugin runs elsewhere has its chats there, so this host lists none of them.
	if why := AwayText(cfg); why != "" {
		return nil, nil, &Refusal{Why: Away, Text: why}
	}
	var platforms []string
	for _, target := range host.Targets(cfg) {
		if !slices.Contains(platforms, target.Kind) {
			platforms = append(platforms, target.Kind)
		}
	}
	places := host.Places(ctx, cfg.Profile())
	for _, place := range places {
		if !slices.Contains(platforms, place.App) {
			platforms = append(platforms, place.App)
		}
	}
	slices.Sort(platforms)
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform == "" {
		return places, platforms, nil
	}
	places = slices.DeleteFunc(places, func(place gateway.Place) bool { return !strings.EqualFold(place.App, platform) })
	if len(places) == 0 && !slices.ContainsFunc(platforms, func(name string) bool { return strings.EqualFold(name, platform) }) {
		set := "none"
		if len(platforms) > 0 {
			set = strings.Join(platforms, ", ")
		}
		return nil, platforms, &Refusal{Why: Unknown, Text: "No targets were found for " + platform + ". Chat apps set up: " + set + "."}
	}
	return places, platforms, nil
}
