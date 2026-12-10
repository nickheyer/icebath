package transport

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// Content part types representing images.
var imageParts = []string{"image", "image_url", "input_image"}

// Tokens estimates token count for body at ~4 characters per token, pricing images at image
// and ignoring opaque encrypted reasoning blobs.
func Tokens(body map[string]any, image int) int {
	if messages, ok := body["messages"]; ok {
		return (chars(messages, "", image) + chars(body["system"], "", image) + chars(body["tools"], "", image) +
			chars(body["toolConfig"], "", image)) / 4
	}
	if input, ok := body["input"]; ok {
		return (chars(input, "", image) + chars(body["instructions"], "", image) + chars(body["tools"], "", image)) / 4
	}
	total := 0
	for k, v := range body {
		total += chars(v, k, image)
	}
	return total / 4
}

// chars estimates serialized character count for v under parent, pricing image parts at image*4 and skipping opaque reasoning.
func chars(v any, parent string, image int) int {
	switch c := v.(type) {
	case nil:
		return 0
	case string:
		return utf8.RuneCountInString(c)
	case map[string]any:
		if picture, text := picturePart(c); picture {
			return max(image, 0)*4 + utf8.RuneCountInString(text)
		}
		kind, _ := c["type"].(string)
		sum := 0
		for k, value := range c {
			sum += utf8.RuneCountInString(k) + 6
			if !opaqueReasoning(kind, parent, k) {
				sum += chars(value, k, image)
			}
		}
		return sum
	case []any:
		sum := 2 * len(c)
		for _, item := range c {
			sum += chars(item, parent, image)
		}
		return sum
	case []map[string]any:
		sum := 2 * len(c)
		for _, item := range c {
			sum += chars(item, parent, image)
		}
		return sum
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return len(raw)
	}
	switch d := decoded.(type) {
	case nil:
		return 0
	case string:
		return utf8.RuneCountInString(d)
	case map[string]any, []any:
		return chars(d, parent, image)
	}
	// Scalar JSON value (number or boolean).
	return len(raw)
}

// picturePart reports whether c is an image content part across supported wire formats, returning any companion text.
func picturePart(c map[string]any) (bool, string) {
	if kind, ok := c["type"].(string); ok && slices.Contains(imageParts, kind) {
		for _, key := range []string{"image_url", "image", "source", "file_id"} {
			if _, has := c[key]; has {
				text, _ := c["text"].(string)
				return true, text
			}
		}
	}
	if _, typed := c["type"]; typed {
		return false, ""
	}
	if image, ok := c["image"].(map[string]any); ok && image["format"] != nil && image["source"] != nil {
		return true, ""
	}
	if inline, ok := c["inlineData"].(map[string]any); ok {
		mime, _ := inline["mimeType"].(string)
		return strings.HasPrefix(strings.ToLower(mime), "image/"), ""
	}
	return false, ""
}

// opaqueReasoning reports whether key under parent/kind contains encrypted reasoning or signature data excluded from token estimates.
func opaqueReasoning(kind, parent, key string) bool {
	switch key {
	case "encrypted_content", "thoughtSignature", "redactedContent":
		return true
	case "signature":
		return kind == "thinking" || kind == "reasoning.text" || parent == "reasoningText"
	case "data":
		return kind == "redacted_thinking" || kind == "reasoning.encrypted"
	}
	return false
}
