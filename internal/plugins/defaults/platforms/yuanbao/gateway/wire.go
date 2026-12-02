package gateway

import (
	"encoding/json"
	"strings"
	"sync/atomic"

	"google.golang.org/protobuf/encoding/protowire"
)

// Kinds of frame the socket carries
const (
	asRequest  = 0
	asResponse = 1
	asPush     = 2
	asPushAck  = 3
)

// What the frames that keep the connection are named, and where they go
const (
	cmdBind    = "auth-bind"
	cmdPing    = "ping"
	cmdKickout = "kickout"
	connAccess = "conn_access"
	// Where everything of the chats themselves goes
	proxy = "yuanbao_openclaw_proxy"
)

// Number icebath is known to Yuanbao by among the programs that run bots
const instance = "17"

// What every frame starts with
type head struct {
	Type    int
	Command string
	Seq     uint64
	ID      string
	Module  string
	Ack     bool
	Status  int64
}

// Number of the last frame this program sent
var sequence atomic.Uint64

// Next number in the order of the frames this program sends
func next() uint64 {
	return sequence.Add(1) & (1<<32 - 1)
}

// A message under construction: fields that hold nothing are left out, as Yuanbao's own programs leave them
type message []byte

func (m message) text(field protowire.Number, value string) message {
	if value == "" {
		return m
	}
	return protowire.AppendString(protowire.AppendTag(m, field, protowire.BytesType), value)
}

func (m message) number(field protowire.Number, value int64) message {
	if value == 0 {
		return m
	}
	return protowire.AppendVarint(protowire.AppendTag(m, field, protowire.VarintType), uint64(value))
}

func (m message) nested(field protowire.Number, value []byte) message {
	return protowire.AppendBytes(protowire.AppendTag(m, field, protowire.BytesType), value)
}

// One frame: its head, and what it carries when it carries anything
func frame(h head, data []byte) []byte {
	ack := int64(0)
	if h.Ack {
		ack = 1
	}
	out := message{}.nested(1, message{}.number(1, int64(h.Type)).text(2, h.Command).number(3, int64(h.Seq)).text(4, h.ID).text(5, h.Module).
		number(6, ack).number(10, h.Status))
	if len(data) > 0 {
		out = out.nested(2, data)
	}
	return out
}

// The fields of a message as they came, each number with every value it has
type fields map[protowire.Number][]field

type field struct {
	kind   protowire.Type
	number uint64
	bytes  []byte
}

// Reads the fields of a message, false for bytes that are no message
func parse(data []byte) (fields, bool) {
	out := fields{}
	for len(data) > 0 {
		number, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			return nil, false
		}
		data = data[n:]
		var one field
		one.kind = kind
		switch kind {
		case protowire.VarintType:
			one.number, n = protowire.ConsumeVarint(data)
		case protowire.BytesType:
			one.bytes, n = protowire.ConsumeBytes(data)
		case protowire.Fixed32Type:
			var value uint32
			value, n = protowire.ConsumeFixed32(data)
			one.number = uint64(value)
		case protowire.Fixed64Type:
			one.number, n = protowire.ConsumeFixed64(data)
		default:
			return nil, false
		}
		if n < 0 {
			return nil, false
		}
		data = data[n:]
		out[number] = append(out[number], one)
	}
	return out, true
}

func (f fields) text(number protowire.Number) string {
	if values := f[number]; len(values) > 0 && values[0].kind == protowire.BytesType {
		return strings.ToValidUTF8(string(values[0].bytes), "�")
	}
	return ""
}

func (f fields) number(number protowire.Number) int64 {
	if values := f[number]; len(values) > 0 && values[0].kind == protowire.VarintType {
		return int64(values[0].number)
	}
	return 0
}

func (f fields) bytes(number protowire.Number) []byte {
	if values := f[number]; len(values) > 0 && values[0].kind == protowire.BytesType {
		return values[0].bytes
	}
	return nil
}

// Every message nested under the number
func (f fields) each(number protowire.Number) []fields {
	var out []fields
	for _, value := range f[number] {
		if value.kind != protowire.BytesType {
			continue
		}
		if nested, ok := parse(value.bytes); ok {
			out = append(out, nested)
		}
	}
	return out
}

// Reads one frame into its head and what it carries
func unframe(data []byte) (head, []byte, bool) {
	all, ok := parse(data)
	if !ok {
		return head{}, nil, false
	}
	h, ok := parse(all.bytes(1))
	if !ok {
		return head{}, nil, false
	}
	return head{Type: int(h.number(1)), Command: h.text(2), Seq: uint64(h.number(3)), ID: h.text(4), Module: h.text(5), Ack: h.number(6) != 0,
		Status: h.number(10)}, all.bytes(2), true
}

// One part of a message's body: what kind it is, and what it holds
type element struct {
	Type    string  `json:"msg_type"`
	Content content `json:"msg_content"`
}

type content struct {
	Text   string            `json:"text,omitempty"`
	UUID   string            `json:"uuid,omitempty"`
	Format int64             `json:"image_format,omitempty"`
	Data   string            `json:"data,omitempty"`
	Desc   string            `json:"desc,omitempty"`
	Ext    string            `json:"ext,omitempty"`
	Sound  string            `json:"sound,omitempty"`
	Images []picture         `json:"image_info_array,omitempty"`
	Index  int64             `json:"index,omitempty"`
	URL    string            `json:"url,omitempty"`
	Size   int64             `json:"file_size,omitempty"`
	Name   string            `json:"file_name,omitempty"`
	More   map[string]string `json:"ext_map,omitempty"`
}

type picture struct {
	Type   int64  `json:"type,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Width  int64  `json:"width,omitempty"`
	Height int64  `json:"height,omitempty"`
	URL    string `json:"url,omitempty"`
}

func (e element) encode() []byte {
	c := e.Content
	body := message{}.text(1, c.Text).text(2, c.UUID).number(3, c.Format).text(4, c.Data).text(5, c.Desc).text(6, c.Ext).text(7, c.Sound)
	for _, image := range c.Images {
		body = body.nested(8, message{}.number(1, image.Type).number(2, image.Size).number(3, image.Width).number(4, image.Height).text(5, image.URL))
	}
	body = body.number(9, c.Index).text(10, c.URL).number(11, c.Size).text(12, c.Name)
	out := message{}.text(1, e.Type)
	if len(body) > 0 {
		out = out.nested(2, body)
	}
	return out
}

func decodeElement(f fields) element {
	out := element{Type: f.text(1)}
	c, ok := parse(f.bytes(2))
	if !ok {
		return out
	}
	out.Content = content{Text: c.text(1), UUID: c.text(2), Format: c.number(3), Data: c.text(4), Desc: c.text(5), Ext: c.text(6), Sound: c.text(7),
		Index: c.number(9), URL: c.text(10), Size: c.number(11), Name: c.text(12)}
	for _, image := range c.each(8) {
		out.Content.Images = append(out.Content.Images, picture{Type: image.number(1), Size: image.number(2), Width: image.number(3),
			Height: image.number(4), URL: image.text(5)})
	}
	for _, entry := range c.each(999) {
		if key := entry.text(1); key != "" {
			if out.Content.More == nil {
				out.Content.More = map[string]string{}
			}
			out.Content.More[key] = entry.text(2)
		}
	}
	return out
}

// A message taken back, as Yuanbao names it
type recalled struct {
	Seq int64  `json:"msg_seq"`
	ID  string `json:"msg_id"`
}

// What Yuanbao tells the bot of: a message someone wrote, or one someone took back
type push struct {
	Command   string
	From      string
	To        string
	Nickname  string
	Group     string
	GroupName string
	Seq       int64
	ID        string
	Body      []element
	Custom    string
	Owner     string
	Recalled  []recalled
}

func decodePush(data []byte) (push, bool) {
	f, ok := parse(data)
	if !ok {
		return push{}, false
	}
	out := push{Command: f.text(1), From: f.text(2), To: f.text(3), Nickname: f.text(4), Group: f.text(6), GroupName: f.text(7), Seq: f.number(8),
		ID: strings.TrimSpace(f.text(12)), Custom: f.text(14), Owner: f.text(16)}
	if out.ID == "" {
		out.ID = f.text(11)
	}
	for _, one := range f.each(13) {
		out.Body = append(out.Body, decodeElement(one))
	}
	for _, one := range f.each(17) {
		out.Recalled = append(out.Recalled, recalled{Seq: one.number(1), ID: one.text(2)})
	}
	return out, out.From != "" || len(out.Body) > 0 || out.Command != ""
}

// Reads what Yuanbao tells of when it comes as JSON, which some of its services send in place of the binary form, each field under
// either of the names its services give it
func decodeJSONPush(data []byte) (push, bool) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		return push{}, false
	}
	text := func(names ...string) string {
		for _, name := range names {
			var value string
			if json.Unmarshal(raw[name], &value) == nil && value != "" {
				return value
			}
			var number json.Number
			if json.Unmarshal(raw[name], &number) == nil && number != "" {
				return number.String()
			}
		}
		return ""
	}
	out := push{Command: text("callback_command"), From: text("from_account", "From_Account"), To: text("to_account", "To_Account"),
		Nickname: text("sender_nickname", "nick_name"), Group: text("group_code", "GroupId", "group_id"), GroupName: text("group_name"),
		ID: text("msg_id", "msg_key", "MsgKey"), Custom: text("cloud_custom_data", "CloudCustomData"), Owner: text("bot_owner_id", "botOwnerId")}
	var seq json.Number
	for _, name := range []string{"msg_seq", "MsgSeq"} {
		if json.Unmarshal(raw[name], &seq) == nil && seq != "" {
			out.Seq, _ = seq.Int64()
			break
		}
	}
	json.Unmarshal(raw["recall_msg_seq_list"], &out.Recalled)
	var body []map[string]json.RawMessage
	for _, name := range []string{"msg_body", "MsgBody"} {
		if json.Unmarshal(raw[name], &body) == nil && len(body) > 0 {
			break
		}
	}
	for _, one := range body {
		var e element
		for _, name := range []string{"msg_type", "MsgType"} {
			if json.Unmarshal(one[name], &e.Type) == nil && e.Type != "" {
				break
			}
		}
		for _, name := range []string{"msg_content", "MsgContent"} {
			held := one[name]
			if len(held) == 0 {
				continue
			}
			// What a part holds comes as an object, as an object written into a string, or as plain text
			var written string
			if json.Unmarshal(held, &written) == nil {
				if json.Unmarshal([]byte(written), &e.Content) != nil {
					e.Content = content{Text: written}
				}
			} else {
				json.Unmarshal(held, &e.Content)
			}
			break
		}
		out.Body = append(out.Body, e)
	}
	return out, out.From != "" || len(out.Body) > 0 || out.Command != ""
}

// One message of a chat record a person passed on
type forwarded struct {
	Sender string
	Plain  string
	Parts  []forwardedPart
}

type forwardedPart struct {
	Type  int64
	Text  string
	Media []forwardedMedia
}

type forwardedMedia struct {
	Type, URL, Name, ID string
	Size                int64
}

// Reads a chat record a person passed on, false for one of another kind than a list of messages
func decodeForwarded(data []byte) ([]forwarded, bool) {
	f, ok := parse(data)
	if !ok || f.number(1) != 1 {
		return nil, false
	}
	var out []forwarded
	for _, one := range f.each(5) {
		record := forwarded{Sender: one.text(1), Plain: one.text(3)}
		for _, part := range one.each(4) {
			held := forwardedPart{Type: part.number(1), Text: part.text(2)}
			for _, media := range part.each(3) {
				held.Media = append(held.Media, forwardedMedia{Type: media.text(1), URL: media.text(2), Name: media.text(4), Size: media.number(5),
					ID: media.text(15)})
			}
			record.Parts = append(record.Parts, held)
		}
		out = append(out, record)
	}
	return out, true
}
