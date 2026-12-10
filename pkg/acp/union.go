package acp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// tagged marshals value as a JSON object with key: tag prepended.
func tagged(key, tag string, value any) ([]byte, error) {
	data, err := encode(value)
	if err != nil {
		return nil, err
	}
	data = bytes.TrimSpace(data)
	if len(data) < 2 || data[0] != '{' {
		return nil, fmt.Errorf("%s must marshal to a JSON object", tag)
	}
	head := "{" + strconv.Quote(key) + ":" + strconv.Quote(tag)
	if rest := bytes.TrimSpace(data[1:]); !bytes.Equal(rest, []byte("}")) {
		return append([]byte(head+","), rest...), nil
	}
	return []byte(head + "}"), nil
}

// tagOf extracts the string discriminator under key from a JSON object.
func tagOf(data []byte, key string) string {
	var members map[string]json.RawMessage
	if json.Unmarshal(data, &members) != nil {
		return ""
	}
	var tag string
	json.Unmarshal(members[key], &tag)
	return tag
}

// ContentBlock is a discriminated union of content payloads, preserving unknown types in Other and Raw.
type ContentBlock struct {
	Text     *TextContent
	Image    *MediaContent
	Audio    *MediaContent
	Link     *ResourceLink
	Resource *EmbeddedResource
	// Populated for unrecognized "type" values.
	Other string
	Raw   json.RawMessage
}

// TextBlock constructs a plain text ContentBlock.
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
	return nil, errors.New("empty content block")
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
		return errors.New("content block missing type")
	default:
		b.Other, b.Raw = kind, bytes.Clone(data)
		return nil
	}
}

// ToolCallContent is a discriminated union of tool output payloads.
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
	return nil, errors.New("empty tool call content")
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
		return fmt.Errorf("unknown tool call content type %q", kind)
	}
}

// SessionUpdate is a discriminated union of session notification updates, preserving unknown types in Other and Raw.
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
	// Populated for unrecognized "sessionUpdate" values.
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
	return nil, errors.New("empty session update")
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
		return errors.New("session update missing type")
	default:
		u.Other, u.Raw = kind, bytes.Clone(data)
		return nil
	}
}

// PermissionOutcome represents the user's selected permission option or cancellation.
type PermissionOutcome struct {
	// Selected option ID, empty when Cancelled is true.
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
		return fmt.Errorf("unknown permission outcome %q", held.Outcome)
	}
	return nil
}

// ConfigChoice represents a selectable option value.
type ConfigChoice struct {
	Meta        Meta   `json:"_meta,omitempty"`
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// ConfigGroup groups related ConfigChoice options under a heading.
type ConfigGroup struct {
	Meta    Meta           `json:"_meta,omitempty"`
	Group   string         `json:"group"`
	Name    string         `json:"name"`
	Options []ConfigChoice `json:"options"`
}

// SessionConfigOption represents a session setting as either a select list or a boolean toggle.
type SessionConfigOption struct {
	Meta        Meta
	ID          string
	Name        string
	Description string
	// Option category such as "mode", "model", or "thought_level".
	Category string
	// Uses On when Boolean is true; otherwise Value selects from Choices or Groups.
	Boolean bool
	On      bool
	Value   string
	Choices []ConfigChoice
	Groups  []ConfigGroup
}

// configOption is the wire representation of SessionConfigOption.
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
		// Distinguish grouped options from flat choices by checking for a "group" field.
		var probe []map[string]json.RawMessage
		if err := json.Unmarshal(held.Options, &probe); err != nil {
			return err
		}
		if len(probe) > 0 && probe[0]["group"] != nil {
			return json.Unmarshal(held.Options, &o.Groups)
		}
		return json.Unmarshal(held.Options, &o.Choices)
	default:
		return fmt.Errorf("unknown session config option type %q", kind)
	}
}
