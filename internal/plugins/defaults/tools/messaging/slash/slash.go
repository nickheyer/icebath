package slash

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/messaging/send"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/slashmatch"
)

type commands struct {
	// Chat app registry whose gateway host sends.
	apps *gateway.Registry
}

// Register registers /send, which sends a message to a connected chat app from any session.
func Register(registry *slash.Registry, apps *gateway.Registry) {
	registry.Register(commands{apps: apps})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{
		Name:  "send",
		Usage: "<target> <message>",
		Help:  "Send a message to a connected chat app, such as /send telegram Build finished. /send list shows the targets",
		Run:   c.send,
		Mode:  slashmatch.ModeMixed,
		Values: func(ctx context.Context, ask slash.Ask) []slash.Value {
			// A chat app user may not send elsewhere, so the targets are never offered to one.
			host := c.apps.Host()
			if host == nil || ask.Config == nil || !access.Local(ask.Platform) {
				return nil
			}
			values := []slash.Value{{Text: "list", About: "Show the targets"}}
			places, _, err := send.Places(ctx, ask.Config, host, "")
			if err != nil {
				return values
			}
			for _, place := range places {
				values = append(values, slash.Value{Text: place.Target, About: strings.TrimSpace(place.AppTitle + " " + place.Chat.Title)})
			}
			return values
		},
	}}
}

// send posts the rest of the line to the target named by its first word, or lists the targets for "list [platform]". Only a person at
// an icebath client may send or list: a message from any chat app, the HTTP API or a schedule would otherwise make the bot message
// chats and people its sender cannot reach, and the list would show them every chat the bot is in.
func (c commands) send(ctx context.Context, call *slash.Call) (string, error) {
	if call.Config == nil {
		return "", errors.New("Could not read the profile settings, so nothing was sent.")
	}
	if !access.Local(call.Platform) || call.Commands != nil {
		return "", errors.New("Only a person at an icebath client can send messages to other chats with /send.")
	}
	host := c.apps.Host()
	if host == nil {
		return "", send.Stopped()
	}
	aim, message, _ := strings.Cut(strings.TrimSpace(call.Argument), " ")
	if strings.EqualFold(aim, "list") {
		return c.list(ctx, call, strings.TrimSpace(message))
	}
	if aim == "" || strings.TrimSpace(message) == "" {
		return "", errors.New("Use /send <target> <message>, such as /send telegram Build finished. /send list shows the targets.")
	}
	posted, err := send.Message(ctx, call.Config, host, send.Ask{Target: aim, Message: message, Session: call.SessionID})
	if err != nil {
		return "", err
	}
	if posted.Promised {
		return "This session's reply already goes to " + posted.Place.Target + ", so nothing extra was sent.", nil
	}
	out := "Sent to " + posted.Place.Target + "."
	if posted.Place.Home {
		out = "Sent to the " + posted.Place.AppTitle + " home chat (" + posted.Place.Target + ")."
	}
	// The text went out but an attachment did not, so the command fails and a caller does not count the delivery as made.
	if len(posted.Dropped) > 0 {
		return "", errors.New(out + " Some attachments were not sent. " + strings.Join(posted.Dropped, " "))
	}
	return out, nil
}

// list shows the targets of every chat app set up for the profile, or of platform, grouped by app. An app with no discovered chats is
// listed too, since it still sends to its home chat or to a chat named by ID.
func (c commands) list(ctx context.Context, call *slash.Call, platform string) (string, error) {
	places, platforms, err := send.Places(ctx, call.Config, c.apps.Host(), platform)
	if err != nil {
		return "", err
	}
	if len(platforms) == 0 {
		return "No chat app is set up for this profile. Set one up in /settings, then send with /send <target> <message>.", nil
	}
	var out strings.Builder
	out.WriteString("Targets:\n")
	for _, app := range platforms {
		if platform != "" && !strings.EqualFold(app, platform) {
			continue
		}
		held := slices.DeleteFunc(slices.Clone(places), func(place gateway.Place) bool { return !strings.EqualFold(place.App, app) })
		if len(held) == 0 {
			out.WriteString(app + ": no chats were discovered yet. Send with " + app + ":<chat_id>, or " + app + " alone for its home chat.\n")
			continue
		}
		out.WriteString(held[0].AppTitle + ":\n")
		for _, place := range held {
			out.WriteString("- " + place.Target)
			if place.Chat.Title != "" {
				out.WriteString(" (" + place.Chat.Title + ")")
			}
			if place.Home {
				out.WriteString(", home chat")
			}
			out.WriteString("\n")
		}
	}
	out.WriteString("A chat that is not listed can still be named by ID, as platform:chat_id, with a thread after another colon. " +
		"A bare app name sends to its home chat.")
	return out.String(), nil
}
