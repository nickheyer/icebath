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

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ShownArguments formats call arguments for display using d.Shown while preserving key order and raw literal formatting
// for unmodified values. Non-object inputs or failing Shown functions return "{}" so sensitive data never leaks.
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
	// Pass a deep copy so in-place mutations inside Shown remain detectable.
	if out, ok := respell(text, args, d.project(cfg, cloned(args).(map[string]any))); ok {
		return out
	}
	return "{}"
}

// project runs d.Shown and normalizes nil returns to an empty map.
func (d Def) project(cfg *config.Config, args map[string]any) map[string]any {
	if shown := d.Shown(cfg, args); shown != nil {
		return shown
	}
	return map[string]any{}
}

// Show returns message as a client gets it: a tool result with its typed result (Result) in Message.result, a user message with the
// text the user typed when a pre_llm_call hook replaced it for the model, and an assistant message with ToolCall.Shown populated (or
// cleared) by registered Shown hooks. A changed message is a clone, and the original message pointer comes back when nothing changed.
// Model-sent Arguments remain untouched.
func (r *Registry) Show(cfg *config.Config, message *sessionsv1.Message) *sessionsv1.Message {
	// Restore raw user text when a pre_llm_call hook replaced the model-visible prompt.
	if typed := message.GetWithheld(); typed != "" && message.GetRole() == sessionsv1.Role_ROLE_USER {
		shown := proto.CloneOf(message)
		shown.Text = typed
		return shown
	}
	if message.GetRole() == sessionsv1.Role_ROLE_TOOL {
		shown := proto.CloneOf(message)
		shown.Result = r.Result(message)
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

// hiding indexes registered tools that define a Shown filter, keeping the first per tool name.
func (r *Registry) hiding() map[string]Def {
	out := map[string]Def{}
	for _, def := range r.root().Tools() {
		if _, ok := out[def.Name]; !ok && def.Shown != nil {
			out[def.Name] = def
		}
	}
	return out
}

// shownCalls implements Shown for tool_call, masking nested tool invocations in all supported payload shapes
// while leaving unmasked calls intact. Unparseable stringified call lists collapse to "[]".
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

// showCall applies the target tool's Shown filter to a single call map, returning the updated map and whether it matched.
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
		// Normalize nil arguments to {} so Shown can inspect or populate defaults.
		if projected := def.project(cfg, map[string]any{}); len(projected) > 0 {
			shown["arguments"] = projected
		}
	default:
		shown["arguments"] = map[string]any{}
	}
	return shown, true
}

// showListed recursively masks tool_call entries across slices, single call objects, or JSON-encoded strings.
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

// cloned deep-copies JSON-decoded maps and slices so mutations do not affect the source value.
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

// respell re-encodes value while preserving the original JSON formatting, key order, and unmodified scalar spellings from text.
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

// spelled captures the structure and raw scalar tokens of a parsed JSON document.
type spelled struct {
	// '{' for objects, '[' for arrays, 0 for scalars.
	kind    byte
	text    []byte
	keys    []string
	members map[string]*spelled
	items   []*spelled
}

// spell parses text into a spelled syntax tree and reports whether any object contained duplicate keys.
func spell(text []byte) (*spelled, bool, error) {
	r := speller{decoder: json.NewDecoder(bytes.NewReader(text)), text: text}
	tree, err := r.read()
	return tree, r.repeated, err
}

// speller tracks state while scanning a JSON token stream.
type speller struct {
	decoder *json.Decoder
	text    []byte
	// True if any object defined the same key more than once.
	repeated bool
}

// read parses the next JSON value from the decoder, capturing raw scalar slices without leading delimiters.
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

// write serializes value preserving original key order, added keys (sorted), array positions, and unchanged scalar spellings.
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
	// Re-decode the original scalar token so formatting is preserved only when the underlying value is equal.
	var was any
	if s.kind == 0 && json.Unmarshal(s.text, &was) == nil && reflect.DeepEqual(was, value) {
		out.Write(s.text)
		return nil
	}
	return encodeInto(out, value)
}

// writeKey encodes an object key and trailing colon, prefixed with a comma when before > 0.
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

// encodeInto writes value as compact single-line JSON without HTML escaping.
func encodeInto(out *bytes.Buffer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}
	out.Truncate(out.Len() - 1)
	return nil
}
