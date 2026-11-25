package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// The value as a JSON object with one more member first, which tells what kind of thing it is
func tagged(key, tag string, value any) ([]byte, error) {
	data, err := encode(value)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSpace(data)
	if len(data) < 2 || data[0] != '{' {
		return nil, fmt.Errorf("a %s is no object", tag)
	}
	head := "{" + strconv.Quote(key) + ":" + strconv.Quote(tag)
	if rest := bytes.TrimSpace(data[1:]); !bytes.Equal(rest, []byte("}")) {
		return append([]byte(head+","), rest...), nil
	}
	return []byte(head + "}"), nil
}

// The text a JSON object holds under a key that tells what kind of thing it is, empty when it holds none
func tagOf(data []byte, key string) string {
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) != nil {
		return ""
	}
	var tag string
	json.Unmarshal(members[key], &tag)
	return tag
}

// One block of content: text, a picture, a sound, a link to a resource or a resource itself. One of them is set; a block of a kind
// this package does not know keeps its kind and what it held
type ContentBlock struct {
	Text     *TextContent
	Image    *MediaContent
	Audio    *MediaContent
	Link     *ResourceLink
	Resource *EmbeddedResource
	// The kind of a block that is none of the above, and the block as it came
	Other string
	Raw   json.RawMessage
}

// A block of text
func TextBlock(text string) ContentBlock { return ContentBlock{Text: &TextContent{Text: text}} }

func (b ContentBlock) MarshalJSON() ([]byte, error) {
	switch {
	case b.Text != nil:
		return tagged("type", "text", b.Text)
	case b.Image != nil:
		return tagged("type", "image", b.Image)
	case b.Audio != nil:
		return tagged("type", "audio", b.Audio)
	case b.Link != nil:
		return tagged("type", "resource_link", b.Link)
	case b.Resource != nil:
		return tagged("type", "resource", b.Resource)
	case len(b.Raw) > 0:
		return b.Raw, nil
	}
	return nil, errors.New("a block of content holds nothing")
}

func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	*b = ContentBlock{}
	switch kind := tagOf(data, "type"); kind {
	case "text":
		b.Text = &TextContent{}
		return json.Unmarshal(data, b.Text)
	case "image":
		b.Image = &MediaContent{}
		return json.Unmarshal(data, b.Image)
	case "audio":
		b.Audio = &MediaContent{}
		return json.Unmarshal(data, b.Audio)
	case "resource_link":
		b.Link = &ResourceLink{}
		return json.Unmarshal(data, b.Link)
	case "resource":
		b.Resource = &EmbeddedResource{}
		return json.Unmarshal(data, b.Resource)
	case "":
		return errors.New("a block of content does not say what kind it is")
	default:
		b.Other, b.Raw = kind, bytes.Clone(data)
		return nil
	}
}

// What a call of a tool shows: content, a change to a file, or a terminal of the client. One of them is set
type ToolCallContent struct {
	Content  *ContentBlock
	Diff     *Diff
	Terminal *TerminalRef
}

func (c ToolCallContent) MarshalJSON() ([]byte, error) {
	switch {
	case c.Content != nil:
		return tagged("type", "content", struct {
			Content ContentBlock `json:"content"`
		}{*c.Content})
	case c.Diff != nil:
		return tagged("type", "diff", c.Diff)
	case c.Terminal != nil:
		return tagged("type", "terminal", c.Terminal)
	}
	return nil, errors.New("what a call of a tool shows holds nothing")
}

func (c *ToolCallContent) UnmarshalJSON(data []byte) error {
	*c = ToolCallContent{}
	switch kind := tagOf(data, "type"); kind {
	case "content":
		var held struct {
			Content ContentBlock `json:"content"`
		}
		if err := json.Unmarshal(data, &held); err != nil {
			return err
		}
		c.Content = &held.Content
		return nil
	case "diff":
		c.Diff = &Diff{}
		return json.Unmarshal(data, c.Diff)
	case "terminal":
		c.Terminal = &TerminalRef{}
		return json.Unmarshal(data, c.Terminal)
	default:
		return fmt.Errorf("what a call of a tool shows is of the kind %q, which is none there is", kind)
	}
}

// One thing a session did that its client is told: a part of a message, a call of a tool or what changed of one, a plan, the
// commands, the mode, the options, the title, or how full the window is. One of them is set; an update of a kind this package does
// not know keeps its kind and what it held
type SessionUpdate struct {
	UserMessage    *MessageChunk
	AgentMessage   *MessageChunk
	AgentThought   *MessageChunk
	ToolCall       *ToolCall
	ToolCallUpdate *ToolCallUpdate
	Plan           *Plan
	Commands       *AvailableCommands
	Mode           *CurrentMode
	Config         *ConfigOptions
	Info           *SessionInfoUpdate
	Usage          *UsageUpdate
	// The kind of an update that is none of the above, and the update as it came
	Other string
	Raw   json.RawMessage
}

func (u SessionUpdate) MarshalJSON() ([]byte, error) {
	const key = "sessionUpdate"
	switch {
	case u.UserMessage != nil:
		return tagged(key, "user_message_chunk", u.UserMessage)
	case u.AgentMessage != nil:
		return tagged(key, "agent_message_chunk", u.AgentMessage)
	case u.AgentThought != nil:
		return tagged(key, "agent_thought_chunk", u.AgentThought)
	case u.ToolCall != nil:
		return tagged(key, "tool_call", u.ToolCall)
	case u.ToolCallUpdate != nil:
		return tagged(key, "tool_call_update", u.ToolCallUpdate)
	case u.Plan != nil:
		return tagged(key, "plan", u.Plan)
	case u.Commands != nil:
		return tagged(key, "available_commands_update", u.Commands)
	case u.Mode != nil:
		return tagged(key, "current_mode_update", u.Mode)
	case u.Config != nil:
		return tagged(key, "config_option_update", u.Config)
	case u.Info != nil:
		return tagged(key, "session_info_update", u.Info)
	case u.Usage != nil:
		return tagged(key, "usage_update", u.Usage)
	case len(u.Raw) > 0:
		return u.Raw, nil
	}
	return nil, errors.New("an update of a session holds nothing")
}

func (u *SessionUpdate) UnmarshalJSON(data []byte) error {
	*u = SessionUpdate{}
	switch kind := tagOf(data, "sessionUpdate"); kind {
	case "user_message_chunk":
		u.UserMessage = &MessageChunk{}
		return json.Unmarshal(data, u.UserMessage)
	case "agent_message_chunk":
		u.AgentMessage = &MessageChunk{}
		return json.Unmarshal(data, u.AgentMessage)
	case "agent_thought_chunk":
		u.AgentThought = &MessageChunk{}
		return json.Unmarshal(data, u.AgentThought)
	case "tool_call":
		u.ToolCall = &ToolCall{}
		return json.Unmarshal(data, u.ToolCall)
	case "tool_call_update":
		u.ToolCallUpdate = &ToolCallUpdate{}
		return json.Unmarshal(data, u.ToolCallUpdate)
	case "plan":
		u.Plan = &Plan{}
		return json.Unmarshal(data, u.Plan)
	case "available_commands_update":
		u.Commands = &AvailableCommands{}
		return json.Unmarshal(data, u.Commands)
	case "current_mode_update":
		u.Mode = &CurrentMode{}
		return json.Unmarshal(data, u.Mode)
	case "config_option_update":
		u.Config = &ConfigOptions{}
		return json.Unmarshal(data, u.Config)
	case "session_info_update":
		u.Info = &SessionInfoUpdate{}
		return json.Unmarshal(data, u.Info)
	case "usage_update":
		u.Usage = &UsageUpdate{}
		return json.Unmarshal(data, u.Usage)
	case "":
		return errors.New("an update of a session does not say what kind it is")
	default:
		u.Other, u.Raw = kind, bytes.Clone(data)
		return nil
	}
}

// What a person answered a request for permission with: the option they picked, or nothing, the prompt having been stopped
type PermissionOutcome struct {
	// The option picked, empty when the prompt was stopped
	OptionID  string
	Cancelled bool
}

func (o PermissionOutcome) MarshalJSON() ([]byte, error) {
	if o.Cancelled || o.OptionID == "" {
		return []byte(`{"outcome":"cancelled"}`), nil
	}
	return tagged("outcome", "selected", struct {
		OptionID string `json:"optionId"`
	}{o.OptionID})
}

func (o *PermissionOutcome) UnmarshalJSON(data []byte) error {
	var held struct {
		Outcome  string `json:"outcome"`
		OptionID string `json:"optionId"`
	}
	if err := json.Unmarshal(data, &held); err != nil {
		return err
	}
	switch held.Outcome {
	case "selected":
		*o = PermissionOutcome{OptionID: held.OptionID}
	case "cancelled":
		*o = PermissionOutcome{Cancelled: true}
	default:
		return fmt.Errorf("the answer to a request for permission is %q, which is none there is", held.Outcome)
	}
	return nil
}

// One choice of an option of a session
type ConfigChoice struct {
	Meta        Meta   `json:"_meta,omitempty"`
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Choices of an option under a heading of their own
type ConfigGroup struct {
	Meta    Meta           `json:"_meta,omitempty"`
	Group   string         `json:"group"`
	Name    string         `json:"name"`
	Options []ConfigChoice `json:"options"`
}

// Something a person sets on a session: one of several choices, plain or under headings, or a switch
type SessionConfigOption struct {
	Meta        Meta
	ID          string
	Name        string
	Description string
	// What the option is of, such as mode, model or thought_level, which an editor may show in a place of its own
	Category string
	// A switch when true, whose value On is; else a choice, whose value Value is, among Choices or, when any, Groups
	Boolean bool
	On      bool
	Value   string
	Choices []ConfigChoice
	Groups  []ConfigGroup
}

// The option as it travels
type configOption struct {
	Meta         Meta            `json:"_meta,omitempty"`
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	Category     string          `json:"category,omitempty"`
	CurrentValue any             `json:"currentValue"`
	Options      json.RawMessage `json:"options,omitempty"`
}

func (o SessionConfigOption) MarshalJSON() ([]byte, error) {
	out := configOption{Meta: o.Meta, ID: o.ID, Name: o.Name, Description: o.Description, Category: o.Category}
	if o.Boolean {
		out.CurrentValue = o.On
		return tagged("type", "boolean", out)
	}
	out.CurrentValue = o.Value
	var err error
	if len(o.Groups) > 0 {
		out.Options, err = encode(o.Groups)
	} else {
		choices := o.Choices
		if choices == nil {
			choices = []ConfigChoice{}
		}
		out.Options, err = encode(choices)
	}
	if err != nil {
		return nil, err
	}
	return tagged("type", "select", out)
}

func (o *SessionConfigOption) UnmarshalJSON(data []byte) error {
	var held configOption
	if err := json.Unmarshal(data, &held); err != nil {
		return err
	}
	*o = SessionConfigOption{Meta: held.Meta, ID: held.ID, Name: held.Name, Description: held.Description, Category: held.Category}
	switch kind := tagOf(data, "type"); kind {
	case "boolean":
		o.Boolean = true
		o.On, _ = held.CurrentValue.(bool)
		return nil
	case "select":
		o.Value, _ = held.CurrentValue.(string)
		if len(held.Options) == 0 {
			return nil
		}
		// The choices come plain, or under headings, which a group tells by the name of its heading
		var probe []map[string]json.RawMessage
		if err := json.Unmarshal(held.Options, &probe); err != nil {
			return err
		}
		if len(probe) > 0 && probe[0]["group"] != nil {
			return json.Unmarshal(held.Options, &o.Groups)
		}
		return json.Unmarshal(held.Options, &o.Choices)
	default:
		return fmt.Errorf("an option of a session is of the kind %q, which is none there is", kind)
	}
}
