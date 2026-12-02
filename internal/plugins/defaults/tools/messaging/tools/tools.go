package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the tool
const Name = "send_message"

const description = "Send a message to a connected messaging platform, list the places a message can go to, or react to a message.\n\n" +
	"IMPORTANT: When the user asks to send to a specific channel or person (not just a bare platform name), call " +
	"send_message(action='list') FIRST to see available targets, then use the exact target from the list.\n\n" +
	"Do not use it to answer the chat you are talking in: your reply is posted there for you."

// What the tool asks of the host of the chat apps
type host interface {
	Targets(cfg *config.Config) []runner.Target
	Places(ctx context.Context, profile string) []gateway.Place
	Post(ctx context.Context, profile, session, aim, markdown string) (gateway.Posted, error)
	Mark(ctx context.Context, profile, aim, message, emoji string, off bool) (gateway.Place, string, error)
}

type registrant struct {
	// The host of the chat apps, nil where there is none
	host func() host
}

func Register(registry *tools.Registry, apps *gateway.Gateway) {
	registry.Register(registrant{host: func() host {
		// A nil host of the chat apps is no host at all, which an interface holding a nil pointer would not say
		if apps == nil {
			return nil
		}
		return apps
	}})
}

// A failure as the model reads it
func failed(format string, args ...any) string {
	return tools.JSON(map[string]any{"error": fmt.Sprintf(format, args...)})
}

// An argument of the call as text
func text(call *tools.Call, name string) string {
	value, _ := call.Args[name].(string)
	return strings.TrimSpace(value)
}

// A place as the model is told of it
func shown(place gateway.Place) map[string]any {
	out := map[string]any{"target": place.Target, "platform": place.App}
	if place.Chat.Title != "" {
		out["name"] = place.Chat.Title
	}
	if place.Chat.Kind != "" {
		out["type"] = place.Chat.Kind
	}
	if place.Chat.Topic != "" {
		out["topic"] = place.Chat.Topic
	}
	if place.Home {
		out["home"] = true
	}
	return out
}

func (r registrant) run(ctx context.Context, call *tools.Call) string {
	host := r.host()
	if host == nil {
		return failed("No chat app runs in this icebath, so there is nowhere to send a message.")
	}
	profile := call.Env.Config.Profile()
	action := strs.Filled(strings.ToLower(text(call, "action")), "send")
	aim := text(call, "target")
	switch action {
	case "list":
		places := host.Places(ctx, profile)
		targets := make([]any, len(places))
		for i, place := range places {
			targets[i] = shown(place)
		}
		out := map[string]any{"targets": targets, "count": len(targets), "note": "Name a place by its target. A platform alone, such as " +
			"telegram, names its home chat. A chat that is not listed can still be named by its id, as platform:chat_id, with a thread " +
			"after another colon."}
		if len(targets) == 0 {
			out["note"] = "No chat app is connected for this profile, so there is nowhere to send a message."
		}
		return tools.JSON(out)
	case "react", "unreact":
		off := action == "unreact"
		emoji := text(call, "emoji")
		switch {
		case aim == "" && off:
			return failed("'target' is required when action='unreact'")
		case aim == "" || emoji == "" && !off:
			return failed("Both 'target' and 'emoji' are required when action='react'")
		}
		place, message, err := host.Mark(ctx, profile, aim, text(call, "message_id"), emoji, off)
		if err != nil {
			if errors.Is(err, gateway.ErrNoMarks) {
				return failed("%s has no message reactions a bot can set.", strs.Filled(place.AppTitle, aim))
			}
			return failed("Reaction failed: %s", strs.Full(err.Error()))
		}
		return tools.JSON(map[string]any{"success": true, "target": place.Target, "message_id": message})
	case "send":
		message, _ := call.Args["message"].(string)
		if aim == "" || strings.TrimSpace(message) == "" {
			return failed("Both 'target' and 'message' are required when action='send'")
		}
		posted, err := host.Post(ctx, profile, call.SessionID, aim, message)
		if err != nil {
			if ctx.Err() != nil {
				return failed("Interrupted")
			}
			return failed("Send failed: %s", strs.Full(err.Error()))
		}
		place := posted.Place
		if posted.Promised {
			return tools.JSON(map[string]any{"success": true, "skipped": true, "reason": "auto_delivery_duplicate_target", "target": place.Target,
				"note": fmt.Sprintf("Skipped send_message to %s. The final response of this run is already delivered to that same target. Put "+
					"the intended user-facing content in your final response instead, or use a different target if you want an additional "+
					"message.", place.Target)})
		}
		out := map[string]any{"success": true, "target": place.Target, "message_id": posted.Sent.ID()}
		if place.Home {
			out["note"] = fmt.Sprintf("Sent to %s home channel (chat_id: %s)", place.App, place.Chat.ID)
		}
		if posted.Told {
			out["mirrored"] = true
		}
		return tools.JSON(out)
	}
	return failed("Unknown action %q. Use send, list, react or unreact.", action)
}

// The tool is offered once the profile has a chat app turned on and set up
func (r registrant) offered(env *tools.Env) bool {
	host := r.host()
	return env != nil && env.Config != nil && host != nil && len(host.Targets(env.Config)) > 0
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: "messaging", Title: "Send message", About: "Write to a chat of one of your chat apps", Group: "Messaging",
		Icon: tools.IconWrite, Subject: "target",
		Schema: tools.Schema(description, []string{}, map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"send", "list", "react", "unreact"},
				"description": "Action to perform. 'send' (default) sends a message. 'list' returns the places a message can go to across " +
					"connected platforms. 'react' sets an emoji on a message and 'unreact' takes it off."},
			"target": tools.Property("string", "Delivery target. Format: 'platform' (uses its home chat), 'platform:#channel-name', "+
				"'platform:chat_id', or 'platform:chat_id:thread_id' for Telegram topics and Discord threads. Examples: 'telegram', "+
				"'telegram:-1001234567890:17585', 'discord:999888777:555444333', 'discord:#bot-home', 'slack:#engineering', "+
				"'signal:+15551234567', 'matrix:!roomid:server.org'."),
			"message": tools.Property("string", "The message text to send, in Markdown. To send a file, put MEDIA:/absolute/path on a line "+
				"of its own."),
			"emoji": tools.Property("string", "The emoji to react with, for action='react' and 'unreact'. Slack and Mattermost take the "+
				"name of an emoji, such as thumbsup."),
			"message_id": tools.Property("string", "The message to react to, for action='react' and 'unreact'. Defaults to the last "+
				"message a person wrote in that chat."),
		}),
		Handler: r.run, Check: r.offered, Effect: tools.Mutates, Unfocused: true,
		Lacks: func(*tools.Env) string { return "It needs a chat app that is turned on and set up." },
	}}
}
