package promptcache

import (
	"bytes"
	"encoding/json"

	"golang.org/x/crypto/blake2b"
)

// Piece is one part of a sent request in prefix order: its kind and a digest that ignores key order and cache marker moves
type Piece struct {
	Kind string
	Sum  [16]byte
}

// The head keys of a request body in prefix order, with the kind each is reported as, over every wire's spelling
var heads = [...]struct{ key, kind string }{
	{"tools", "tools"}, {"toolConfig", "tools"}, {"system", "system"}, {"instructions", "system"}, {"systemInstruction", "system"},
}

// The keys of a request body that hold its messages or input items
var bodies = [...]string{"messages", "input", "contents"}

// Pieces cuts a sent body into the model, the tools, the system prompt, then each message or input item. It is nil for a body that is not
// a JSON object
func Pieces(body []byte) []Piece {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var request map[string]any
	if decoder.Decode(&request) != nil || request == nil {
		return nil
	}
	model := request["model"]
	if !truthy(model) {
		model = request["modelId"]
	}
	pieces := []Piece{{Kind: "model", Sum: digest(model)}}
	for _, head := range heads {
		if value := request[head.key]; truthy(value) {
			pieces = append(pieces, Piece{Kind: head.kind, Sum: digest(value)})
		}
	}
	for _, key := range bodies {
		if items, ok := request[key].([]any); ok {
			for _, item := range items {
				pieces = append(pieces, Piece{Kind: itemKind(item), Sum: digest(item)})
			}
		}
	}
	return pieces
}

// Diverged names the kind of the first piece of previous that current no longer carries: none while current extends it, truncated when
// current is shorter, unknown with nothing to compare against
func Diverged(previous, current []Piece) string {
	if len(previous) == 0 {
		return "unknown"
	}
	for i, before := range previous {
		if i >= len(current) {
			return "truncated"
		}
		if current[i] != before {
			return before.Kind
		}
	}
	return "none"
}

func digest(value any) [16]byte {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(rendered(value))
	var sum [16]byte
	if hash, err := blake2b.New(len(sum), nil); err == nil {
		hash.Write(bytes.TrimSuffix(buffer.Bytes(), []byte("\n")))
		copy(sum[:], hash.Sum(nil))
	}
	return sum
}

// rendered returns the value as the provider renders it into the prompt: no cache markers, and a lone text part read as its text
func rendered(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			if !isMarker(key, item) {
				out[key] = rendered(item)
			}
		}
		if content, ok := out["content"].([]any); ok && len(content) == 1 {
			if part, ok := content[0].(map[string]any); ok && len(part) == 2 && part["type"] == "text" {
				if text, ok := part["text"]; ok {
					out["content"] = text
				}
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(value))
		for _, item := range value {
			if !onlyMarkers(item) {
				out = append(out, rendered(item))
			}
		}
		return out
	}
	return value
}

// isMarker reports a cache breakpoint: an ephemeral cache_control, never a tool schema property of that name, or a cachePoint block
func isMarker(key string, value any) bool {
	marker, ok := value.(map[string]any)
	if !ok {
		return false
	}
	_, typed := marker["type"]
	return key == "cache_control" && marker["type"] == "ephemeral" || key == "cachePoint" && typed
}

func onlyMarkers(item any) bool {
	block, ok := item.(map[string]any)
	if !ok || len(block) == 0 {
		return false
	}
	for key, value := range block {
		if !isMarker(key, value) {
			return false
		}
	}
	return true
}

func itemKind(item any) string {
	fields, ok := item.(map[string]any)
	if !ok {
		return "other"
	}
	kind := fields["role"]
	if !truthy(kind) {
		kind = fields["type"]
	}
	name, _ := kind.(string)
	switch name {
	case "system", "developer":
		return "system"
	case "user":
		return "user"
	case "assistant", "model", "function_call", "reasoning":
		return "assistant"
	case "tool", "function", "function_call_output":
		return "tool"
	}
	return "other"
}

// truthy reports a decoded JSON value that is not null, false, zero or empty
func truthy(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case string:
		return value != ""
	case json.Number:
		number, err := value.Float64()
		return err != nil || number != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}
