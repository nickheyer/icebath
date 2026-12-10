package transport

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// Part types that carry a picture
var imageParts = []string{"image", "image_url", "input_image"}

// Rough tokens of the context a request body holds, about four characters a token: its messages with the system prompt and tools beside
// them, a Responses body's input, instructions and tools, otherwise all of it. Each picture at the image price, and encrypted reasoning at
// nothing, since its ciphertext is not what the provider bills for it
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

// Characters of a value as the wire holds it, found under the parent key: a picture part at the characters of its tokens at the image
// price, encrypted reasoning at none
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
	// A number or true/false, as the wire writes it
	return len(raw)
}

// picturePart reports whether a map is a picture of a wire, with the text beside it: a typed image part with its source, a Converse image
// block, or inline image data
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

// opaqueReasoning reports whether the value under key, in a map of the type found under the parent key, is encrypted reasoning: a Responses
// item's encrypted content, the signature of signed thinking, the data of redacted thinking, or the reasoning blob of a Converse part or of
// a generateContent part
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
