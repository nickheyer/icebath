package tools

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Arguments of a call as a person sees them. For a tool with Shown they are read as the JSON object the tool receives, handed to Shown,
// and written back the way the model wrote them: the keys in the order the model gave them, each key once, and every value Shown left
// alone spelled as the model spelled it. Arguments Shown hides nothing of come back as they are. Arguments that are no JSON object show
// as {}, and so do the arguments of a Shown that fails, so nothing of them leaks. A tool without Shown shows them as the model wrote them
func (d Def) ShownArguments(cfg *config.Config, arguments string) (shown string) {
	if d.Shown == nil {
		return arguments
	}
	defer func() {
		if recover() != nil {
			shown = "{}"
		}
	}()
	text := cmp.Or(arguments, "{}")
	var args map[string]any
	if json.Unmarshal([]byte(text), &args) != nil || args == nil {
		return "{}"
	}
	// Shown gets a copy, so what it changes in place never reads as the arguments it was handed
	if out, ok := respell(text, args, d.project(cfg, cloned(args).(map[string]any))); ok {
		return out
	}
	return "{}"
}

// What Shown makes of the arguments, an object of none when it gives nothing back
func (d Def) project(cfg *config.Config, args map[string]any) map[string]any {
	if shown := d.Shown(cfg, args); shown != nil {
		return shown
	}
	return map[string]any{}
}

// Message with the Shown of each tool call set from ShownArguments where the call's tool has Shown and what it shows differs from the
// arguments, and cleared on every other call: a clone when a call changes, otherwise the message itself. The arguments stay as the model
// wrote them
func (r *Registry) Show(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	// A message a pre_llm_call hook withheld shows what the user typed, which no model is sent
	if typed := message.GetWithheld(); typed != "" && message.GetRole() == sessionsv1.Role_ROLE_USER {
		shown := proto.CloneOf(message)
		shown.Text = typed
		return shown
	}
	calls := message.GetToolCalls()
	if len(calls) == 0 {
		return message
	}
	hiding := r.hiding()
	var shown *sessionsv1.Message
	for i, call := range calls {
		want := ""
		if def, ok := hiding[call.GetName()]; ok {
			if projected := def.ShownArguments(cfg, call.GetArguments()); projected != call.GetArguments() {
				want = projected
			}
		}
		if want == call.GetShown() {
			continue
		}
		if shown == nil {
			shown = proto.Clone(message).(*sessionsv1.Message)
		}
		shown.ToolCalls[i].Shown = want
	}
	if shown == nil {
		return message
	}
	return shown
}

// Tools whose arguments carry what no one may see, by name: of the tools of one name, the first that has Shown
func (r *Registry) hiding() map[string]Def {
	out := map[string]Def{}
	for _, def := range r.root().Tools() {
		if _, ok := out[def.Name]; !ok && def.Shown != nil {
			out[def.Name] = def
		}
	}
	return out
}

// Shown of tool_call. Each call in its arguments that names a tool whose arguments carry what no one may see holds them as that tool shows
// them, in every form tool search reads the calls in, a tool_call run by a tool_call included. A list of calls written as text that holds
// no JSON may name such a tool, so it shows as an empty list. Everything else stays as the model wrote it
func (r *Registry) shownCalls(cfg *config.Config, args map[string]any) map[string]any {
	hiding := r.hiding()
	if len(hiding) == 0 {
		return args
	}
	shown, _ := showCall(cfg, hiding, args)
	if listed, touched := showListed(cfg, hiding, args["calls"]); touched {
		shown = maps.Clone(shown)
		shown["calls"] = listed
	}
	return shown
}

// One call of a tool_call as a person sees it. For a call that names a tool whose arguments carry what no one may see: a copy holding the
// arguments as that tool shows them, arguments that are neither a JSON object nor text holding one shown as an object of none, and true.
// Any other call as it is
func showCall(cfg *config.Config, hiding map[string]Def, call map[string]any) (map[string]any, bool) {
	name, _ := call["name"].(string)
	def, ok := hiding[strings.TrimSpace(name)]
	if !ok {
		return call, false
	}
	shown := maps.Clone(call)
	switch arguments := call["arguments"].(type) {
	case map[string]any:
		shown["arguments"] = def.project(cfg, cloned(arguments).(map[string]any))
	case string:
		shown["arguments"] = def.ShownArguments(cfg, arguments)
	case nil:
		// Tool search reads no arguments as an object of none, which Shown may add to
		if projected := def.project(cfg, map[string]any{}); len(projected) > 0 {
			shown["arguments"] = projected
		}
	default:
		shown["arguments"] = map[string]any{}
	}
	return shown, true
}

// Calls of a tool_call as a person sees them, in the form the model wrote them: a list of calls, one call, or text holding either. True
// when they changed: they hold a call that names a tool whose arguments carry what no one may see, or they are text that holds no JSON
func showListed(cfg *config.Config, hiding map[string]Def, listed any) (any, bool) {
	switch v := listed.(type) {
	case []any:
		var shown []any
		for i, item := range v {
			call, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if masked, touched := showCall(cfg, hiding, call); touched {
				if shown == nil {
					shown = slices.Clone(v)
				}
				shown[i] = masked
			}
		}
		if shown == nil {
			return listed, false
		}
		return shown, true
	case map[string]any:
		return showCall(cfg, hiding, v)
	case string:
		var decoded any
		if json.Unmarshal([]byte(v), &decoded) != nil {
			return "[]", true
		}
		inner, touched := showListed(cfg, hiding, decoded)
		if !touched {
			return listed, false
		}
		if text, ok := respell(v, decoded, inner); ok {
			return text, true
		}
		return "[]", true
	}
	return listed, false
}

// Copy of a value decoded from JSON whose objects and lists are its own, so a change to the copy leaves the value as it was
func cloned(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloned(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloned(item)
		}
		return out
	}
	return value
}

// JSON of a value read from the text, which may have changed since: the text itself while the value is still the one read, no object of
// the text names a key twice and the text is valid UTF-8, otherwise the value spelled the way the text spells it (spelled.write). False
// when the text holds no JSON value or the value can't be written as JSON
func respell(text string, read, value any) (string, bool) {
	tree, repeated, err := spell([]byte(text))
	if err != nil {
		return "", false
	}
	if !repeated && utf8.ValidString(text) && reflect.DeepEqual(read, value) {
		return text, true
	}
	var out bytes.Buffer
	if tree.write(&out, value) != nil {
		return "", false
	}
	return strings.ToValidUTF8(out.String(), string(utf8.RuneError)), true
}

// JSON value as the text it was read from spells it: a scalar's own text, an object's keys in the order they first appear with the last
// value of each, which is the one a decoder keeps, or a list's items
type spelled struct {
	// '{' for an object, '[' for a list, 0 for a scalar
	kind    byte
	text    []byte
	keys    []string
	members map[string]*spelled
	items   []*spelled
}

// Reads the JSON value of the text, and whether an object of it names a key twice
func spell(text []byte) (*spelled, bool, error) {
	r := speller{decoder: json.NewDecoder(bytes.NewReader(text)), text: text}
	tree, err := r.read()
	return tree, r.repeated, err
}

// Reader of the values of one JSON text
type speller struct {
	decoder *json.Decoder
	text    []byte
	// An object of the text names a key twice
	repeated bool
}

// Next value of the text. A scalar's text is what lies between the end of the token before it and its own end, with the space, colon or
// comma in front cut off
func (r *speller) read() (*spelled, error) {
	start := min(r.decoder.InputOffset(), int64(len(r.text)))
	token, err := r.decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		s := &spelled{kind: '{', members: map[string]*spelled{}}
		for r.decoder.More() {
			key, err := r.decoder.Token()
			if err != nil {
				return nil, err
			}
			name, _ := key.(string)
			member, err := r.read()
			if err != nil {
				return nil, err
			}
			if _, seen := s.members[name]; seen {
				r.repeated = true
			} else {
				s.keys = append(s.keys, name)
			}
			s.members[name] = member
		}
		_, err = r.decoder.Token()
		return s, err
	case json.Delim('['):
		s := &spelled{kind: '['}
		for r.decoder.More() {
			item, err := r.read()
			if err != nil {
				return nil, err
			}
			s.items = append(s.items, item)
		}
		_, err = r.decoder.Token()
		return s, err
	}
	end := min(max(r.decoder.InputOffset(), start), int64(len(r.text)))
	return &spelled{text: bytes.TrimLeft(r.text[start:end], " \t\r\n:,")}, nil
}

// Writes the value as JSON the way the text it was read from spells it: an object's keys in the order the text gives them, each once,
// then the keys the value added in sorted order; a list's items in their places; and a scalar the value still holds as the text writes
// it. Whatever changed is written anew
func (s *spelled) write(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case map[string]any:
		if s.kind != '{' {
			break
		}
		out.WriteByte('{')
		n := 0
		for _, key := range s.keys {
			item, ok := v[key]
			if !ok {
				continue
			}
			if err := writeKey(out, key, n); err != nil {
				return err
			}
			if err := s.members[key].write(out, item); err != nil {
				return err
			}
			n++
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if _, read := s.members[key]; read {
				continue
			}
			if err := writeKey(out, key, n); err != nil {
				return err
			}
			if err := encodeInto(out, v[key]); err != nil {
				return err
			}
			n++
		}
		out.WriteByte('}')
		return nil
	case []any:
		if s.kind != '[' {
			break
		}
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			var err error
			if i < len(s.items) {
				err = s.items[i].write(out, item)
			} else {
				err = encodeInto(out, item)
			}
			if err != nil {
				return err
			}
		}
		out.WriteByte(']')
		return nil
	}
	// The text is decoded again to compare, so a scalar is written as the text spells it only where that text holds this very value
	var was any
	if s.kind == 0 && json.Unmarshal(s.text, &was) == nil && reflect.DeepEqual(was, value) {
		out.Write(s.text)
		return nil
	}
	return encodeInto(out, value)
}

// Writes the key of an object's member and its colon, after a comma when members came before it
func writeKey(out *bytes.Buffer, key string, before int) error {
	if before > 0 {
		out.WriteByte(',')
	}
	if err := encodeInto(out, key); err != nil {
		return err
	}
	out.WriteByte(':')
	return nil
}

// Writes the value as JSON on one line, with no escapes for HTML
func encodeInto(out *bytes.Buffer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}
