package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name is the tool name for sending messages to connected platforms.
const Name = "send_message"

const description = "Send a message to a connected messaging platform, list available targets, or react to a message.\n\n" +
	"IMPORTANT: When the user asks to send to a specific channel or person (not just a bare platform name), call " +
	"send_message(action='list') FIRST to see available targets, then use the exact target from the list.\n\n" +
	"Do not use it to answer the active chat: your normal reply is already delivered there."

// host abstracts gateway operations needed by send_message.
type host interface {
	Targets(cfg *config.Config) []runner.Target
	Places(ctx context.Context, profile string) []gateway.Place
	Post(ctx context.Context, profile, session, aim, markdown string) (gateway.Posted, error)
	Mark(ctx context.Context, profile, aim, message, emoji string, off bool) (gateway.Place, string, error)
}

type registrant struct {
	// Returns the gateway host, or nil when unavailable.
	host func() host
}

func Register(registry *tools.Registry, apps *gateway.Gateway) {
	registry.Register(registrant{host: func() host {
		// Guard against typed nil pointers in the host interface.
		if apps == nil {
			return nil
		}
		return apps
	}})
}

// failed formats a JSON error response for the model.
func failed(format string, args ...any) string {
	return tools.JSON(map[string]any{"error": fmt.Sprintf(format, args...)})
}

// text extracts a trimmed string argument from call.Args.
func text(call *tools.Call, name string) string {
	value, _ := call.Args[name].(string)
	return strings.TrimSpace(value)
}

// shown formats a gateway place as a target map for the model.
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
		return failed("No messaging platform is configured in this icebath instance.")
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
		out := map[string]any{"targets": targets, "count": len(targets), "note": "Use a target to address a destination. A bare platform, such as " +
			"telegram, means its home chat. An unlisted chat can still be addressed by ID, as platform:chat_id, with a thread " +
			"after another colon."}
		if len(targets) == 0 {
			out["note"] = "No messaging platform is connected for this profile."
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
				return failed("%s does not support bot message reactions.", strs.Filled(place.AppTitle, aim))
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
				"note": fmt.Sprintf("Skipped send_message to %s. This run's final response is already delivered to that same target. Put "+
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
		// The text went out but an attachment did not, so the send is not reported as a success.
		if len(posted.Dropped) > 0 {
			out["success"], out["partial_success"], out["media_dropped"] = false, true, posted.Dropped
			out["error"] = fmt.Sprintf("Delivery incomplete: the text was sent, but not %s (see media_dropped).",
				strs.Count(len(posted.Dropped), "requested attachment"))
		}
		return tools.JSON(out)
	}
	return failed("Unknown action %q. Use send, list, react or unreact.", action)
}

// offered reports whether the profile has at least one configured messaging target.
func (r registrant) offered(env *tools.Env) bool {
	host := r.host()
	return env != nil && env.Config != nil && host != nil && len(host.Targets(env.Config)) > 0
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: "messaging", Title: "Send message", About: "Send a message to a connected chat platform", Group: "Messaging",
		Icon: tools.IconWrite, Subject: "target",
		Schema: tools.Schema(description, []string{}, map[string]any{
			"action": map[string]any{"type": "string", "enum": []string{"send", "list", "react", "unreact"},
				"description": "Action to perform. 'send' (default) sends a message. 'list' returns available destination targets across " +
					"connected platforms. 'react' adds an emoji reaction and 'unreact' removes it."},
			"target": tools.Property("string", "Delivery target. Format: 'platform' (uses its home chat), 'platform:#channel-name', "+
				"'platform:chat_id', or 'platform:chat_id:thread_id' for Telegram topics and Discord threads. Examples: 'telegram', "+
				"'telegram:-1001234567890:17585', 'discord:999888777:555444333', 'discord:#bot-home', 'slack:#engineering', "+
				"'signal:+15551234567', 'matrix:!roomid:server.org'."),
			"message": tools.Property("string", "The message text to send, in Markdown. To send a file, put MEDIA:/absolute/path on its own "+
				"line."),
			"emoji": tools.Property("string", "The emoji to react with, for action='react' and 'unreact'. Slack and Mattermost take the "+
				"name of an emoji, such as thumbsup."),
			"message_id": tools.Property("string", "Target message ID for action='react' and 'unreact'. Defaults to the latest user message in that chat."),
		}),
		Returns: sendReturns(), Handler: r.run, Check: r.offered, Effect: tools.Mutates, Unfocused: true,
		Lacks: func(*tools.Env) string { return "Requires a configured and enabled messaging platform." },
	}}
}

// sendReturns is the shape of a send_message result: the targets the list action found, or what a send or a reaction did.
func sendReturns() map[string]any {
	target := tools.Returned("", []string{"target", "platform"}, map[string]any{
		"target":   tools.Property("string", "Target to address."),
		"platform": tools.Property("string", "Chat app."),
		"name":     tools.Property("string", "Name of the chat."),
		"type":     tools.Property("string", "Kind of chat."),
		"topic":    tools.Property("string", "Topic of the chat."),
		"home":     tools.Property("boolean", "True for the chat app's home chat."),
	})
	return tools.Returned("", nil, map[string]any{
		"targets":         map[string]any{"type": "array", "items": target, "description": "Places a message can go, for the list action."},
		"count":           tools.Property("integer", "Number of targets."),
		"note":            tools.Property("string", "Words about the targets or the send."),
		"success":         tools.Property("boolean", "True when the message or reaction went out whole."),
		"target":          tools.Property("string", "Where it went."),
		"message_id":      tools.Property("string", "ID of the message the chat app gave, or of the message reacted to."),
		"mirrored":        tools.Property("boolean", "True when other sessions on the same chat were told about the message."),
		"partial_success": tools.Property("boolean", "True when the text went out but an attachment did not."),
		"media_dropped": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
			"description": "Attachments that did not go out, one sentence each naming the file and why."},
		"error":   tools.Property("string", "Why the send was incomplete."),
		"skipped": tools.Property("boolean", "True when the send was skipped because the run's reply goes to the same target."),
		"reason":  tools.Property("string", "Why it was skipped."),
	})
}
