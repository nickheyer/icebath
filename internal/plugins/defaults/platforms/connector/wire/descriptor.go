package wire

import (
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf16"
	"unicode/utf8"
)

// Contract is the relay contract version this link speaks. Versions only ever add fields and ops.
const Contract = 1

// DefaultLimit is the message length assumed when a connector advertises no usable limit.
const DefaultLimit = 4096

// Length units a connector measures its message limit in.
const (
	// Chars counts Unicode code points.
	Chars = "chars"
	// UTF16 counts UTF-16 code units, as Telegram does.
	UTF16 = "utf16"
)

// Outbound op names of the relay contract.
const (
	OpSend         = "send"
	OpEdit         = "edit"
	OpDelete       = "delete"
	OpTyping       = "typing"
	OpFollowUp     = "follow_up"
	OpChatInfo     = "get_chat_info"
	OpMedia        = "send_media"
	OpPrompt       = "prompt"
	OpReact        = "react"
	OpThreadCreate = "thread_create"
	OpThreadRename = "thread_rename"
	OpDraft        = "draft"
	OpTaskCard     = "task_card"
	OpTaskCardStop = "task_card_stop"
)

// legacy is the op set a connector that advertises no ops implements.
var legacy = []string{OpSend, OpEdit, OpTyping, OpFollowUp}

// Descriptor is the capability profile a connector advertises for one fronted chat app at handshake. It is fixed for the life of
// the socket that carried it.
type Descriptor struct {
	Contract int
	// Chat app name (for example "discord") and its human-readable label.
	Platform, Label string
	// Message length limit and the unit it is measured in.
	Limit int
	Unit  string
	// Native draft streaming, edit-based streaming and thread creation.
	Drafts, Edits, Threads bool
	// Markdown dialect the chat app renders ("plain", "markdown_v2", "discord", ...).
	Dialect string
	// Display emoji and system prompt hint for the chat app.
	Emoji, Hint string
	// PIISafe asks for personal details to be redacted from session descriptions.
	PIISafe bool
	// Context reports that the connector attaches surrounding channel messages to addressed group events.
	Context bool
	// InChannel reports that a scheduled job may post its brief top-level and continue in place.
	InChannel bool
	// Blocks reports that the sender renders block-level formatting when frames carry format hints.
	Blocks bool
	// Ops lists the outbound ops the connector implements for this chat app; empty means the legacy set.
	Ops []string
}

// Supports reports whether the connector implements op for this chat app. A connector that advertises nothing implements the legacy
// set, so an op added later is only ever used when advertised.
func (d Descriptor) Supports(op string) bool {
	if len(d.Ops) == 0 {
		return slices.Contains(legacy, op)
	}
	return slices.Contains(d.Ops, op)
}

// Measure returns the length of text in the descriptor's unit.
func (d Descriptor) Measure(text string) int {
	if d.Unit == UTF16 {
		return UTF16Len(text)
	}
	return utf8.RuneCountInString(text)
}

// Coded reports whether the chat app renders code blocks.
func (d Descriptor) Coded() bool {
	return d.Dialect != "" && d.Dialect != "plain"
}

// UTF16Len returns the number of UTF-16 code units in text.
func UTF16Len(text string) int {
	n := 0
	for _, r := range text {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}

// Placeholder returns the descriptor assumed for platform before the connector answers the handshake.
func Placeholder(platform string) Descriptor {
	return Descriptor{Contract: Contract, Platform: platform, Label: "Relay", Limit: DefaultLimit, Edits: true, Dialect: "plain", Unit: Chars,
		Emoji: "🔌"}
}

// readDescriptor decodes a handshake descriptor. Unknown fields are ignored and missing ones take their defaults; a non-positive or
// unreadable limit becomes DefaultLimit and malformed ops become the legacy set, so a malformed descriptor never breaks the handshake.
func readDescriptor(o object) Descriptor {
	d := Descriptor{Contract: Contract, Platform: o.text("platform"), Label: o.text("label"), Drafts: o.flag("supports_draft_streaming"),
		Edits: o.flag("supports_edit"), Threads: o.flag("supports_threads"), Dialect: o.text("markdown_dialect"), Unit: o.text("len_unit"),
		Emoji: "🔌", Hint: o.text("platform_hint"), PIISafe: o.flag("pii_safe"), Context: o.flag("supports_context"),
		InChannel: o.flag("supports_inchannel_continuable"), Blocks: o.flag("supports_block_formatting"), Ops: o.strings("supported_ops")}
	if version, ok := o.number("contract_version"); ok {
		d.Contract = int(version)
	}
	d.Limit = DefaultLimit
	if limit, ok := o.number("max_message_length"); ok && int(limit) > 0 {
		d.Limit = int(limit)
	}
	if d.Unit != UTF16 {
		d.Unit = Chars
	}
	if emoji := o.text("emoji"); emoji != "" {
		d.Emoji = emoji
	}
	if d.Label == "" {
		d.Label = d.Platform
	}
	return d
}

// MarshalJSON writes the descriptor in its handshake form.
func (d Descriptor) MarshalJSON() ([]byte, error) {
	ops := d.Ops
	if ops == nil {
		ops = []string{}
	}
	return json.Marshal(struct {
		Contract  int      `json:"contract_version"`
		Emoji     string   `json:"emoji"`
		Label     string   `json:"label"`
		Unit      string   `json:"len_unit"`
		Dialect   string   `json:"markdown_dialect"`
		Limit     int      `json:"max_message_length"`
		PIISafe   bool     `json:"pii_safe"`
		Platform  string   `json:"platform"`
		Hint      string   `json:"platform_hint"`
		Ops       []string `json:"supported_ops"`
		Blocks    bool     `json:"supports_block_formatting"`
		Context   bool     `json:"supports_context"`
		Drafts    bool     `json:"supports_draft_streaming"`
		Edits     bool     `json:"supports_edit"`
		InChannel bool     `json:"supports_inchannel_continuable"`
		Threads   bool     `json:"supports_threads"`
	}{d.Contract, d.Emoji, d.Label, d.Unit, d.Dialect, d.Limit, d.PIISafe, d.Platform, d.Hint, ops, d.Blocks, d.Context, d.Drafts, d.Edits,
		d.InChannel, d.Threads})
}

// UnmarshalJSON reads a handshake descriptor with the same normalization the link applies to one it receives.
func (d *Descriptor) UnmarshalJSON(data []byte) error {
	o := parse(data)
	if o == nil {
		return errors.New("a connector descriptor must be a JSON object")
	}
	*d = readDescriptor(o)
	return nil
}
