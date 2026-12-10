package promptcache

import (
	"bytes"
	"encoding/json"

	"golang.org/x/crypto/blake2b"
)

// Piece represents a prefix component of a request body with a marker- and key-order-insensitive digest.
type Piece struct {
	Kind string
	Sum  [16]byte
}

// heads maps provider-specific request header fields to canonical piece kinds in prefix order.
var heads = [...]struct{ key, kind string }{
	{"tools", "tools"}, {"toolConfig", "tools"}, {"system", "system"}, {"instructions", "system"}, {"systemInstruction", "system"},
}

// bodies lists request fields that contain message or input arrays.
var bodies = [...]string{"messages", "input", "contents"}

// Pieces splits a JSON request body into prefix-ordered pieces (model, tools, system prompt, and messages), returning nil for non-object JSON.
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

// Diverged returns the kind of the first piece in previous that changed in current, or "none", "truncated", or "unknown".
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

// rendered normalizes a JSON value by stripping cache markers and unwrapping single-element text arrays.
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

// isMarker reports whether key and value represent an ephemeral cache_control or cachePoint breakpoint.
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

// truthy reports whether a decoded JSON value is non-null, non-zero, and non-empty.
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
