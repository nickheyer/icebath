package gateway

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
)

// Discord interaction types.
const (
	applicationCommand = 2
	messageComponent   = 3
	modalSubmit        = 5
)

// threadChannels are the Discord channel types of threads: announcement, public and private.
var threadChannels = []int{10, 11, 12}

// promptPart is one segment of a prompt callback token, in the connector codec's alphabet.
var promptPart = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

// unvouchedCommands are the commands an unadmitted Discord sender's interaction may still run: prompt answers, which the gateway
// limits to the requester, an approver or an admin.
var unvouchedCommands = []string{"approve", "deny"}

// Forwarded implements wire.Handler. A forwarded Discord interaction becomes an ordinary message on the same path as chat, in the lane
// of the channel it was used in, so it keeps its order with that channel's messages without waiting behind other channels; other
// forwards have no handler here and are dropped.
func (c *conn) Forwarded(forward wire.Forward, taken func(error)) {
	var place struct {
		Channel string `json:"channel_id"`
	}
	json.Unmarshal(forward.Body, &place)
	c.enqueue(strings.ToLower(forward.Platform)+"\x00"+place.Channel, func() { c.forwarded(forward, taken) })
}

// forwarded handles one passthrough request. taken is called once a delivered interaction reached its session, or at once for one
// dropped here for good.
func (c *conn) forwarded(forward wire.Forward, taken func(error)) {
	if strings.EqualFold(forward.Platform, "discord") {
		if message, src, answer, ok := c.interaction(forward); ok {
			// The connector forwards interactions from anyone in the server unchecked, so the chat's routing is learned, and the chat
			// attested as a destination, only once the press or the sender is admitted here.
			if press, consumed := c.pressed(answer, message); consumed {
				if press != nil {
					c.learn("discord", src, message.Chat, message.ID, false)
				}
				c.deliver(press, taken)
				return
			}
			if !c.vouched(message) {
				// The connector forwards interactions to every agent of the tenant, so a refusal from each agent that never admitted the
				// sender would only be noise.
				c.link.Log().Info().Str("user", c.link.Hashed(message.From.ID)).Msg("Dropped a Discord interaction from a sender not admitted here")
				taken(nil)
				return
			}
			c.learn("discord", src, message.Chat, message.ID, false)
			message.Taken = taken
			c.link.Receive(message)
			return
		}
	}
	c.link.Log().Info().Str("platform", forward.Platform).Str("method", forward.Method).Str("path", forward.Path).
		Msg("Dropped a connector passthrough request that has no handler")
	taken(nil)
}

// vouched reports whether a forwarded Discord interaction may reach the gateway: its sender's messages reached this agent, the sender
// is an approver or admin, or it only answers a prompt.
func (c *conn) vouched(message gateway.Message) bool {
	if c.apps.admitted(c.state, message.From.ID) || c.authorized(message.From, message.Chat) {
		return true
	}
	word, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(message.Text), "/"), " ")
	if !strings.HasPrefix(strings.TrimSpace(message.Text), "/") || word == "" {
		return false
	}
	c.mu.Lock()
	commands := c.commands
	c.mu.Unlock()
	if slices.Contains(unvouchedCommands, strings.ToLower(word)) {
		return true
	}
	return slices.ContainsFunc(commands, func(command gateway.Command) bool {
		return slices.Contains(unvouchedCommands, strings.ToLower(command.Name)) && names(command, word)
	})
}

// discordUser is the user object of an interaction.
type discordUser struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Global   string `json:"global_name"`
}

// discordOption is an application command option, possibly a subcommand holding options of its own.
type discordOption struct {
	Type    int             `json:"type"`
	Name    string          `json:"name"`
	Value   json.RawMessage `json:"value"`
	Options []discordOption `json:"options"`
}

// interaction decodes a forwarded Discord interaction body into a message, the source the chat's routing is learned from once the
// sender is admitted, and the prompt answer a component press carries. The chat mirrors the connector's own reading of the
// interaction, so a later reply names the session the connector bound it to.
func (c *conn) interaction(forward wire.Forward) (gateway.Message, wire.Source, *wire.Answer, bool) {
	var payload struct {
		Type    int    `json:"type"`
		ID      string `json:"id"`
		Guild   string `json:"guild_id"`
		Channel string `json:"channel_id"`
		Place   struct {
			Type   int    `json:"type"`
			Parent string `json:"parent_id"`
		} `json:"channel"`
		Member struct {
			Nick string      `json:"nick"`
			User discordUser `json:"user"`
		} `json:"member"`
		User    discordUser     `json:"user"`
		Data    json.RawMessage `json:"data"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	if json.Unmarshal(forward.Body, &payload) != nil || payload.Channel == "" {
		return gateway.Message{}, wire.Source{}, nil, false
	}
	var data struct {
		Name       string            `json:"name"`
		Custom     string            `json:"custom_id"`
		Options    []discordOption   `json:"options"`
		Components []json.RawMessage `json:"components"`
	}
	json.Unmarshal(payload.Data, &data)
	text := ""
	switch payload.Type {
	case applicationCommand:
		// Commands become "/name args", the shape the gateway's command dispatcher reads.
		if data.Name != "" {
			text = strings.Join(append([]string{"/" + data.Name}, rendered(data.Options)...), " ")
		}
	case messageComponent:
		text = data.Custom
	case modalSubmit:
		text = submitted(data.Custom, data.Components)
	}
	user := payload.Member.User
	if user.ID == "" {
		user = payload.User
	}
	threaded := payload.Guild != "" && slices.Contains(threadChannels, payload.Place.Type)
	src := wire.Source{Platform: "discord", ChatID: payload.Channel, ChatType: "dm", UserID: user.ID, ScopeID: payload.Guild,
		MessageID: payload.ID, Profile: forward.Profile,
		// The text lane names a user by guild nick, else global name, else username; the interaction carries all three.
		UserName: cmp.Or(payload.Member.Nick, user.Global, user.Username)}
	chat := gateway.Chat{ID: chatID("discord", payload.Channel), Kind: gateway.Direct, Scope: payload.Guild}
	switch {
	case threaded:
		src.ChatType, src.ThreadID, src.ParentChatID = "thread", payload.Channel, payload.Place.Parent
		chat.Kind, chat.Thread = gateway.Group, payload.Channel
		if payload.Place.Parent != "" {
			chat.ID = chatID("discord", payload.Place.Parent)
		}
	case payload.Guild != "":
		// Guild channels are keyed as groups, as the connector's capability binding and the native Discord app key them.
		src.ChatType, chat.Kind = "group", gateway.Group
	}
	// The raw interaction has no chat labels, so it borrows what the text lane last carried for the chat.
	seen := c.state.memory.labeled(payload.Guild + "/" + payload.Channel)
	chat.Title, src.ChatName, src.ChatTopic = seen.Name, seen.Name, seen.Topic
	message := gateway.Message{ID: payload.ID, Chat: chat, Text: text, Mentioned: true,
		From: gateway.Person{ID: user.ID, Name: src.UserName, Aliases: aliases(user.Username)}}
	if c.routable(forward.Profile) {
		message.Profile = forward.Profile
	}
	var answer *wire.Answer
	if payload.Type == messageComponent {
		// A component press whose custom ID is one of this gateway's prompt tokens is a structured prompt answer; any other custom ID
		// stays text.
		if prompt, option, ok := token(data.Custom); ok {
			answer = &wire.Answer{Prompt: prompt, Option: option, Message: payload.Message.ID}
			message.Text = "/" + option
		}
	}
	return message, src, answer, true
}

// token decodes an "hp1:<prompt>:<option>" prompt callback token.
func token(custom string) (string, string, bool) {
	parts := strings.Split(custom, ":")
	if len(parts) != 3 || parts[0] != "hp1" || !promptPart.MatchString(parts[1]) || !promptPart.MatchString(parts[2]) {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// rendered renders command options as text: a scalar contributes its value, a subcommand or subcommand group its name followed by
// its own options.
func rendered(options []discordOption) []string {
	var parts []string
	for _, option := range options {
		if option.Type == 1 || option.Type == 2 {
			if name := strings.TrimSpace(option.Name); name != "" {
				parts = append(parts, name)
			}
			parts = append(parts, rendered(option.Options)...)
			continue
		}
		if value := scalar(option.Value); value != "" {
			parts = append(parts, value)
		}
	}
	return parts
}

// scalar renders a JSON option value: a string unquoted, anything else in its JSON spelling.
func scalar(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}
	if value := strings.TrimSpace(string(raw)); value != "null" {
		return value
	}
	return ""
}

// submitted renders a modal submission: the modal's custom ID, then one "input: value" line per filled input. Inputs sit in action
// rows or in labels, so components are walked depth first.
func submitted(custom string, components []json.RawMessage) string {
	lines := []string{custom}
	stack := slices.Clone(components)
	slices.Reverse(stack)
	for len(stack) > 0 {
		raw := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		var component struct {
			Custom     string            `json:"custom_id"`
			Value      json.RawMessage   `json:"value"`
			Values     []json.RawMessage `json:"values"`
			Components []json.RawMessage `json:"components"`
			Component  json.RawMessage   `json:"component"`
		}
		if json.Unmarshal(raw, &component) != nil {
			continue
		}
		nested := slices.Clone(component.Components)
		if len(component.Component) > 0 && string(component.Component) != "null" {
			nested = append(nested, component.Component)
		}
		slices.Reverse(nested)
		stack = append(stack, nested...)
		value := scalar(component.Value)
		if len(component.Value) == 0 && component.Values != nil {
			var values []string
			for _, item := range component.Values {
				values = append(values, scalar(item))
			}
			value = strings.Join(values, ", ")
		}
		if strings.TrimSpace(value) != "" {
			lines = append(lines, component.Custom+": "+value)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
