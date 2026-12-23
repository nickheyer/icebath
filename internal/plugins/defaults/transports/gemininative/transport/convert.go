package transport

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// interruptedTurn is inserted when a user message immediately follows a tool response without an intervening model turn.
	interruptedTurn = "[The previous response was interrupted before it completed.]"
	// skipSignature instructs Gemini to bypass thought-signature validation on replayed tool calls.
	skipSignature = "skip_thought_signature_validator"
)

// Refusal field keys tracked in Facts.Refused for generateContent requests.
const (
	fieldCallIDs        = "contents.parts.functionCall.id"
	fieldResponseIDs    = "contents.parts.functionResponse.id"
	fieldResponseParts  = "contents.parts.functionResponse.parts"
	fieldJSONWithTools  = "generationConfig.responseMimeType+tools"
	fieldStreamToolArgs = "toolConfig.functionCallingConfig.streamFunctionCallArguments"
)

// shape controls optional generateContent fields and whether thought parts with signatures are replayed.
type shape struct {
	callIDs, responseIDs, responseParts, jsonWithTools bool
	thoughts                                           bool
}

// shapeOf initializes shape from model facts.
func shapeOf(facts provider.Facts) shape {
	return shape{callIDs: facts.Sends(fieldCallIDs), responseIDs: facts.Sends(fieldResponseIDs), responseParts: facts.Sends(fieldResponseParts),
		jsonWithTools: facts.Sends(fieldJSONWithTools)}
}

// toolChoiceModes returns the Gemini function calling mode of an OpenAI tool_choice string, or false for one Gemini has no mode for.
func toolChoiceModes(choice string) (string, bool) {
	switch choice {
	case "auto":
		return "AUTO", true
	case "required":
		return "ANY", true
	case "none":
		return "NONE", true
	}
	return "", false
}

// finishReasons returns the normalized finish reason of a Gemini finish reason, or false for one without a mapping.
func finishReasons(reason string) (string, bool) {
	switch reason {
	case "STOP", "OTHER":
		return "stop", true
	case "MAX_TOKENS", "CONTINUATION":
		return "length", true
	case "SAFETY", "RECITATION":
		return "content_filter", true
	}
	return "", false
}

// contentText extracts plain text from an OpenAI message content value.
func contentText(content any) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var texts []string
		for _, item := range c {
			switch v := item.(type) {
			case string:
				texts = append(texts, v)
			case map[string]any:
				if v["type"] == "text" {
					if s, ok := v["text"].(string); ok {
						texts = append(texts, s)
					}
				}
			}
		}
		return strings.Join(texts, "\n")
	}
	raw, _ := json.Marshal(content)
	return string(raw)
}

// parts converts OpenAI message content into Gemini text and inlineData parts.
func parts(content any) []any {
	list, ok := content.([]any)
	if !ok {
		if text := contentText(content); text != "" {
			return []any{map[string]any{"text": text}}
		}
		return []any{}
	}
	out := []any{}
	for _, item := range list {
		switch v := item.(type) {
		case string:
			out = append(out, map[string]any{"text": v})
		case map[string]any:
			if v["type"] == "text" {
				if s, _ := v["text"].(string); s != "" {
					out = append(out, map[string]any{"text": s})
				}
				continue
			}
			if part := inline(v); part != nil {
				out = append(out, part)
			}
		}
	}
	return out
}

// inline converts a base64 data-URL image or video part into a Gemini inlineData part.
func inline(item map[string]any) map[string]any {
	if item["type"] != "image_url" && item["type"] != "video_url" {
		return nil
	}
	holder, _ := item[transport.Text(item["type"])].(map[string]any)
	address := transport.Text(holder["url"])
	header, encoded, ok := strings.Cut(address, ",")
	if !strings.HasPrefix(address, "data:") || !ok {
		return nil
	}
	clean := strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=' {
			return r
		}
		return -1
	}, encoded)
	raw, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return nil
	}
	mime, _, _ := strings.Cut(strings.TrimPrefix(header, "data:"), ";")
	return map[string]any{"inlineData": map[string]any{"mimeType": mime, "data": base64.StdEncoding.EncodeToString(raw)}}
}

// signature extracts the Google thought signature from extra_content.
func signature(holder map[string]any) string {
	extra, _ := holder["extra_content"].(map[string]any)
	sig := extra["google"]
	if sig == nil {
		sig = extra["thought_signature"]
	}
	if m, ok := sig.(map[string]any); ok {
		sig = m["thought_signature"]
		if sig == nil {
			sig = m["thoughtSignature"]
		}
	}
	return transport.Text(sig)
}

func callID(call map[string]any) string {
	for _, key := range []string{"id", "call_id"} {
		if v := call[key]; v != nil && v != "" {
			return strings.TrimSpace(fmt.Sprint(v))
		}
	}
	return ""
}

// functionCall converts a chat tool call into a Gemini functionCall part with its thought signature.
func functionCall(call map[string]any, ids, skips bool) map[string]any {
	function, _ := call["function"].(map[string]any)
	var args any = map[string]any{}
	if raw := transport.Text(function["arguments"]); raw != "" {
		if !transport.Exact([]byte(raw), &args) {
			args = map[string]any{"_raw": raw}
		}
	}
	if _, ok := args.(map[string]any); !ok {
		args = map[string]any{"_value": args}
	}
	fc := map[string]any{"name": transport.Text(function["name"]), "args": args}
	if id := callID(call); ids && id != "" {
		fc["id"] = id
	}
	part := map[string]any{"functionCall": fc}
	if sig := signature(call); sig != "" {
		part["thoughtSignature"] = sig
	} else if skips {
		part["thoughtSignature"] = skipSignature
	}
	return part
}

// schemaLike reports whether node contains a local JSON Schema $ref.
func schemaLike(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		for k, value := range v {
			if s, ok := value.(string); k == "$ref" && ok && strings.HasPrefix(s, "#/") || schemaLike(value) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, schemaLike)
	}
	return false
}

// functionResponse converts a tool result message into a Gemini functionResponse part.
func functionResponse(message map[string]any, names map[string]string, ids, pictures bool) map[string]any {
	id := transport.Text(message["tool_call_id"])
	name := names[id]
	for _, fallback := range []string{transport.Text(message["name"]), id, "tool"} {
		name = cmp.Or(name, fallback)
	}
	content := contentText(message["content"])
	response := map[string]any{"name": name, "response": map[string]any{"output": content}}
	if trimmed := strings.TrimSpace(content); strings.HasPrefix(trimmed, "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(content), &parsed) == nil && !schemaLike(parsed) {
			response["response"] = parsed
		}
	}
	if ids && id != "" {
		response["id"] = id
	}
	if pictures {
		var images []any
		for _, p := range parts(message["content"]) {
			if part, _ := p.(map[string]any); part["inlineData"] != nil {
				images = append(images, p)
			}
		}
		if len(images) > 0 {
			response["parts"] = images
		}
	}
	return map[string]any{"functionResponse": response}
}

func answers(content map[string]any) bool {
	list, _ := content["parts"].([]any)
	return slices.ContainsFunc(list, func(p any) bool { part, _ := p.(map[string]any); return part["functionResponse"] != nil })
}

// alternate merges consecutive same-role turns and inserts an interrupted model turn between tool responses and user text.
func alternate(contents []map[string]any) []map[string]any {
	merged := []map[string]any{}
	for _, content := range contents {
		if n := len(merged); n > 0 && merged[n-1]["role"] == content["role"] {
			prev := merged[n-1]
			if content["role"] == "user" && answers(prev) != answers(content) {
				merged = append(merged, map[string]any{"role": "model", "parts": []any{map[string]any{"text": interruptedTurn}}})
			} else {
				prev["parts"] = append(prev["parts"].([]any), content["parts"].([]any)...)
				continue
			}
		}
		merged = append(merged, content)
	}
	return merged
}

// contents converts OpenAI chat messages into Gemini contents and systemInstruction.
func contents(messages []any, shaped shape) ([]map[string]any, map[string]any) {
	var system []string
	var out []map[string]any
	names := map[string]string{}
	for _, raw := range messages {
		message, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := transport.Text(message["role"])
		switch role {
		case "system":
			if text := contentText(message["content"]); text != "" {
				system = append(system, text)
			}
			continue
		case "tool", "function":
			out = append(out, map[string]any{"role": "user", "parts": []any{functionResponse(message, names, shaped.responseIDs, shaped.responseParts)}})
			continue
		}
		list := parts(message["content"])
		calls, _ := message["tool_calls"].([]any)
		for _, c := range calls {
			call, ok := c.(map[string]any)
			if !ok {
				continue
			}
			function, _ := call["function"].(map[string]any)
			if id, name := callID(call), transport.Text(function["name"]); id != "" && name != "" {
				names[id] = name
			}
			list = append(list, functionCall(call, shaped.callIDs, !shaped.thoughts))
		}
		// Prepend signed thinking parts when the model accepts replayed thoughts; omit unsigned thoughts.
		if role == "assistant" && shaped.thoughts {
			if sig, reasoning := signature(message), transport.Text(message["reasoning_content"]); sig != "" && reasoning != "" {
				list = append([]any{map[string]any{"thought": true, "text": reasoning, "thoughtSignature": sig}}, list...)
			}
		} else if role == "assistant" && len(list) > 0 {
			if last, _ := list[len(list)-1].(map[string]any); last["functionCall"] == nil {
				if sig := signature(message); sig != "" {
					withSig := map[string]any{"thoughtSignature": sig}
					for k, v := range last {
						withSig[k] = v
					}
					list[len(list)-1] = withSig
				}
			}
		}
		if len(list) > 0 {
			kind := "user"
			if role == "assistant" {
				kind = "model"
			}
			out = append(out, map[string]any{"role": kind, "parts": list})
		}
	}
	var instruction map[string]any
	if joined := strings.TrimSpace(strings.Join(system, "\n")); joined != "" {
		instruction = map[string]any{"role": "system", "parts": []any{map[string]any{"text": joined}}}
	}
	return alternate(out), instruction
}

// declarations converts OpenAI tool definitions into Gemini functionDeclarations.
func declarations(tools any, clean func(map[string]any) (string, map[string]any)) []any {
	var list []any
	switch t := tools.(type) {
	case []any:
		list = t
	case []map[string]any:
		for _, m := range t {
			list = append(list, m)
		}
	}
	var decls []any
	for _, t := range list {
		tool, _ := t.(map[string]any)
		function, _ := tool["function"].(map[string]any)
		name := transport.Text(function["name"])
		if name == "" {
			continue
		}
		decl := map[string]any{"name": name}
		if description := transport.Text(function["description"]); description != "" {
			decl["description"] = description
		}
		if params, ok := function["parameters"].(map[string]any); ok {
			field, cleaned := clean(params)
			decl[field] = cleaned
		}
		decls = append(decls, decl)
	}
	if len(decls) == 0 {
		return nil
	}
	return []any{map[string]any{"functionDeclarations": decls}}
}

// toolConfig converts an OpenAI tool_choice value into a Gemini toolConfig.
func toolConfig(choice any) map[string]any {
	switch c := choice.(type) {
	case string:
		if mode, ok := toolChoiceModes(c); ok {
			return map[string]any{"functionCallingConfig": map[string]any{"mode": mode}}
		}
	case map[string]any:
		function, _ := c["function"].(map[string]any)
		if name := transport.Text(function["name"]); name != "" {
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY", "allowedFunctionNames": []any{name}}}
		}
	}
	return nil
}

// whole parses an integer from a JSON value.
func whole(v any) (int, bool) {
	switch n := v.(type) {
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	case int:
		return n, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int(n), true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}

// thinkingConfig normalizes thinking_config or thinkingConfig into camelCase keys.
func thinkingConfig(raw any) map[string]any {
	config, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	pick := func(key, alias string) any {
		if v, ok := config[key]; ok {
			return v
		}
		return config[alias]
	}
	out := map[string]any{}
	if n, ok := whole(pick("thinkingBudget", "thinking_budget")); ok {
		if _, isText := pick("thinkingBudget", "thinking_budget").(string); !isText {
			out["thinkingBudget"] = n
		}
	}
	if b, ok := pick("includeThoughts", "include_thoughts").(bool); ok {
		out["includeThoughts"] = b
	}
	if s, ok := pick("thinkingLevel", "thinking_level").(string); ok && strings.TrimSpace(s) != "" {
		out["thinkingLevel"] = strings.ToLower(strings.TrimSpace(s))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// roomForThinking reports whether thinking tokens share the output token budget.
func roomForThinking(raw any) bool {
	config := thinkingConfig(raw)
	if include, ok := config["includeThoughts"].(bool); ok && !include {
		return false
	}
	budget, budgeted := config["thinkingBudget"].(int)
	_, level := config["thinkingLevel"]
	return len(config) > 0 && !(budgeted && budget <= 0 && !level)
}

// maxOutput returns the maxOutputTokens cap, raising it to most when unset or when thinking needs headroom.
func maxOutput(requested any, thinking any, most int) int {
	n, _ := whole(requested)
	if n <= 0 || roomForThinking(thinking) {
		return max(n, most)
	}
	return n
}

// jsonOutput converts OpenAI response_format into Gemini MIME type and schema fields.
func jsonOutput(format any, jsonSchema bool) map[string]any {
	f, ok := format.(map[string]any)
	if !ok || f["type"] != "json_object" && f["type"] != "json_schema" {
		return map[string]any{}
	}
	var shape map[string]any
	if f["type"] == "json_schema" {
		spec, _ := f["json_schema"].(map[string]any)
		shape, _ = spec["schema"].(map[string]any)
	}
	switch {
	case shape == nil:
		return map[string]any{"responseMimeType": "application/json"}
	case jsonSchema:
		return map[string]any{"responseMimeType": "application/json", "responseJsonSchema": schema.Inlined(shape)}
	}
	return map[string]any{"responseMimeType": "application/json", "responseSchema": schema.Gemini(shape)}
}

// cleaner returns a parameter-cleaning function producing either parameters or parametersJsonSchema.
func cleaner(jsonSchema bool, schemas provider.Schemas) func(map[string]any) (string, map[string]any) {
	return func(params map[string]any) (string, map[string]any) {
		switch {
		case schemas.Strict:
			return "parameters", schema.Strict(params, schema.Strictness{Flatten: schemas.Flatten, Placeholders: schemas.Placeholders})
		case jsonSchema:
			return "parametersJsonSchema", schema.Inlined(params)
		}
		return "parameters", schema.Gemini(params)
	}
}

// generateBody translates a Chat Completions request body into a Gemini generateContent body.
func generateBody(body map[string]any, facts provider.Facts, jsonSchema, thoughts bool, schemas provider.Schemas) map[string]any {
	shaped := shapeOf(facts)
	shaped.thoughts = thoughts
	messages, _ := body["messages"].([]any)
	if typed, ok := body["messages"].([]map[string]any); ok {
		for _, m := range typed {
			messages = append(messages, m)
		}
	}
	turns, system := contents(messages, shaped)
	tools := declarations(body["tools"], cleaner(jsonSchema, schemas))
	config := toolConfig(body["tool_choice"])
	if len(tools) > 0 && facts.StreamToolArgs == provider.Yes && facts.Sends(fieldStreamToolArgs) {
		calling, _ := config["functionCallingConfig"].(map[string]any)
		if calling == nil || calling["mode"] != "NONE" {
			if config == nil {
				config = map[string]any{}
			}
			if calling == nil {
				calling = map[string]any{}
				config["functionCallingConfig"] = calling
			}
			calling["streamFunctionCallArguments"] = true
		}
	}
	out := map[string]any{"contents": turns}
	// Keep service_tier at the top level for Gemini flex and priority tiers.
	if tier, _ := body["service_tier"].(string); tier != "" {
		out["service_tier"] = tier
	}
	if system != nil {
		out["systemInstruction"] = system
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	if config != nil {
		out["toolConfig"] = config
	}
	thinking := body["thinking_config"]
	if thinking == nil {
		thinking = body["thinkingConfig"]
	}
	requested := body["max_tokens"]
	if requested == nil {
		requested = body["max_completion_tokens"]
	}
	if budget, ok := whole(body["max_output_tokens"]); ok {
		if current, _ := whole(requested); budget > current {
			requested = budget
		}
	}
	generation := map[string]any{}
	if most := maxOutput(requested, thinking, facts.MaxOutput); most > 0 {
		generation["maxOutputTokens"] = most
	}
	if t, ok := body["temperature"]; ok {
		generation["temperature"] = t
	}
	if p, ok := body["top_p"]; ok {
		generation["topP"] = p
	}
	switch stop := body["stop"].(type) {
	case []any:
		if len(stop) > 0 {
			generation["stopSequences"] = stop
		}
	case string:
		if stop != "" {
			generation["stopSequences"] = []any{stop}
		}
	}
	if config := thinkingConfig(thinking); config != nil {
		generation["thinkingConfig"] = config
	}
	output := jsonOutput(body["response_format"], jsonSchema)
	calling, _ := config["functionCallingConfig"].(map[string]any)
	forced := calling["mode"] == "ANY"
	if len(output) > 0 && (forced || len(tools) > 0 && !shaped.jsonWithTools) {
		if forced {
			log.Debug().Msg("Omitted JSON response format because tool_choice forces a function call")
		} else {
			log.Debug().Msg("Omitted JSON response format because the model refuses it alongside tools")
		}
		output = map[string]any{}
	}
	for k, v := range output {
		generation[k] = v
	}
	out["generationConfig"] = generation
	return out
}

// extraOf wraps a part's thoughtSignature into extra_content.
func extraOf(part map[string]any) map[string]any {
	if sig := transport.Text(part["thoughtSignature"]); sig != "" {
		return map[string]any{"google": map[string]any{"thought_signature": sig}}
	}
	return nil
}

// newCallID returns the function call's ID or generates a new one.
func newCallID(fc map[string]any) string {
	if id := transport.Text(fc["id"]); id != "" {
		return id
	}
	return "call_" + strs.Random(6)
}

// marshalArgs marshals a function call argument object to JSON, defaulting to "{}".
func marshalArgs(args any) string {
	if args == nil {
		return "{}"
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// callArguments marshals a function call's args map to JSON, defaulting to "{}".
func callArguments(fc map[string]any) string {
	return marshalArgs(fc["args"])
}

func count(meta map[string]any, key string) int {
	n, _ := whole(meta[key])
	return n
}

// usage converts Gemini usageMetadata into OpenAI usage counts, including thinking tokens in completion_tokens.
func usage(meta map[string]any) map[string]any {
	reasoning := count(meta, "thoughtsTokenCount")
	out := map[string]any{"prompt_tokens": float64(count(meta, "promptTokenCount")),
		"completion_tokens": float64(count(meta, "candidatesTokenCount") + reasoning), "total_tokens": float64(count(meta, "totalTokenCount")),
		"prompt_tokens_details":     map[string]any{"cached_tokens": float64(count(meta, "cachedContentTokenCount"))},
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(reasoning)}}
	return out
}

func envelope(model, object string, choice map[string]any, usage map[string]any) map[string]any {
	out := map[string]any{"id": "chatcmpl-" + strs.Random(6), "object": object, "created": float64(time.Now().Unix()),
		"model": model, "choices": []any{choice}}
	if usage != nil {
		out["usage"] = usage
	}
	return out
}

func candidate(payload map[string]any) map[string]any {
	list, _ := payload["candidates"].([]any)
	if len(list) == 0 {
		return map[string]any{}
	}
	first, _ := list[0].(map[string]any)
	if first == nil {
		return map[string]any{}
	}
	return first
}

// maxJSONPathIndex caps array growth from a single partialArgs jsonPath index.
const maxJSONPathIndex = 100000

// pathStep is one object key or array index segment parsed from a Gemini partialArgs jsonPath.
type pathStep struct {
	key     string
	index   int
	isIndex bool
}

// parseJSONPath parses a Gemini partialArgs jsonPath such as "$.a.b[0]" or "$['a.b']".
func parseJSONPath(path string) ([]pathStep, bool) {
	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "$") {
		return nil, false
	}
	var steps []pathStep
	for i := 1; i < len(path); {
		switch path[i] {
		case '.':
			i++
			start := i
			for i < len(path) && path[i] != '.' && path[i] != '[' {
				i++
			}
			if i == start {
				return nil, false
			}
			steps = append(steps, pathStep{key: path[start:i]})
		case '[':
			i++
			if i >= len(path) {
				return nil, false
			}
			if path[i] == '\'' || path[i] == '"' {
				quote := path[i]
				i++
				var key strings.Builder
				closed := false
				for i < len(path) {
					ch := path[i]
					if ch == '\\' && i+1 < len(path) {
						i++
						key.WriteByte(path[i])
						i++
						continue
					}
					if ch == quote {
						i++
						closed = true
						break
					}
					key.WriteByte(ch)
					i++
				}
				if !closed || i >= len(path) || path[i] != ']' {
					return nil, false
				}
				i++
				steps = append(steps, pathStep{key: key.String()})
				continue
			}
			start := i
			for i < len(path) && path[i] != ']' {
				i++
			}
			if i >= len(path) {
				return nil, false
			}
			idx, err := strconv.Atoi(strings.TrimSpace(path[start:i]))
			if err != nil || idx < 0 || idx > maxJSONPathIndex {
				return nil, false
			}
			i++
			steps = append(steps, pathStep{index: idx, isIndex: true})
		default:
			return nil, false
		}
	}
	return steps, len(steps) > 0
}

// setPath navigates steps inside node, creating intermediate objects or slices as needed, and updates the leaf.
func setPath(node any, steps []pathStep, update func(existing any, exists bool) any) any {
	step, rest := steps[0], steps[1:]
	if step.isIndex {
		list, _ := node.([]any)
		if len(list) <= step.index {
			grown := make([]any, step.index+1)
			copy(grown, list)
			list = grown
		}
		if len(rest) == 0 {
			list[step.index] = update(list[step.index], list[step.index] != nil)
		} else {
			list[step.index] = setPath(list[step.index], rest, update)
		}
		return list
	}
	obj, _ := node.(map[string]any)
	if obj == nil {
		obj = map[string]any{}
	}
	if len(rest) == 0 {
		existing, exists := obj[step.key]
		obj[step.key] = update(existing, exists)
	} else {
		obj[step.key] = setPath(obj[step.key], rest, update)
	}
	return obj
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

// slot tracks incremental state for one streamed function call.
type slot struct {
	index       int
	id          string
	name        string
	last        string
	continuing  bool
	parsed      map[string]any
	openStrings map[string]bool
}

// applyPartial merges one Gemini partialArgs entry into sl.parsed.
func (sl *slot) applyPartial(raw any) error {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	path := strings.TrimSpace(transport.Text(entry["jsonPath"]))
	steps, ok := parseJSONPath(path)
	if !ok {
		return nil
	}
	willContinue, _ := entry["willContinue"].(bool)
	if sl.parsed == nil {
		sl.parsed = map[string]any{}
	}
	if sl.openStrings == nil {
		sl.openStrings = map[string]bool{}
	}
	switch {
	case hasKey(entry, "stringValue"):
		piece, _ := entry["stringValue"].(string)
		var limitErr error
		updated := setPath(sl.parsed, steps, func(existing any, _ bool) any {
			if sl.openStrings[path] {
				if prev, ok := existing.(string); ok {
					if len(prev)+len(piece) > transport.FrameLimit {
						const msg = "The provider sent tool arguments larger than 64 MB, so the reply was stopped."
						limitErr = &transport.StreamError{Body: transport.ErrorBody(map[string]any{"message": msg}, 0), Text: msg}
						return prev
					}
					return prev + piece
				}
			}
			return piece
		})
		if limitErr != nil {
			return limitErr
		}
		if m, ok := updated.(map[string]any); ok {
			sl.parsed = m
		}
		if willContinue {
			sl.openStrings[path] = true
		} else {
			delete(sl.openStrings, path)
		}
	case hasKey(entry, "numberValue"):
		val := entry["numberValue"]
		if m, ok := setPath(sl.parsed, steps, func(any, bool) any { return val }).(map[string]any); ok {
			sl.parsed = m
		}
		delete(sl.openStrings, path)
	case hasKey(entry, "boolValue"):
		val, _ := entry["boolValue"].(bool)
		if m, ok := setPath(sl.parsed, steps, func(any, bool) any { return val }).(map[string]any); ok {
			sl.parsed = m
		}
		delete(sl.openStrings, path)
	case hasKey(entry, "nullValue"):
		if m, ok := setPath(sl.parsed, steps, func(any, bool) any { return nil }).(map[string]any); ok {
			sl.parsed = m
		}
		delete(sl.openStrings, path)
	default:
		if !willContinue {
			delete(sl.openStrings, path)
		}
	}
	return nil
}

// slots tracks streamed tool calls across a turn and stores stripped schema placeholders.
type slots struct {
	keys     []string
	slots    map[string]*slot
	thoughts bool
	// Tool parameter schemas containing placeholder fields to strip from call arguments.
	placed map[string]map[string]any
}

func newSlots() *slots { return &slots{slots: map[string]*slot{}} }

func (s *slots) set(key string, sl *slot) {
	if _, ok := s.slots[key]; !ok {
		s.keys = append(s.keys, key)
	}
	s.slots[key] = sl
}

// hasContinuing reports whether an open progressive function call slot awaits further frames.
func (s *slots) hasContinuing() bool {
	for _, key := range s.keys {
		if sl := s.slots[key]; sl != nil && sl.continuing {
			return true
		}
	}
	return false
}

// of finds an existing slot for an ID-matched or in-flight progressive function call, or returns a fresh key and nil slot.
func (s *slots) of(fc map[string]any) (string, *slot) {
	if id := transport.Text(fc["id"]); id != "" {
		key := "id:" + id
		return key, s.slots[key]
	}
	name := transport.Text(fc["name"])
	for i := len(s.keys) - 1; i >= 0; i-- {
		key := s.keys[i]
		sl := s.slots[key]
		if sl != nil && sl.continuing && (name == "" || sl.name == "" || sl.name == name) {
			return key, sl
		}
	}
	return fmt.Sprintf("call:%d", len(s.keys)), nil
}

func chunk(model string, delta map[string]any, finish string) map[string]any {
	d := map[string]any{"role": "assistant"}
	for k, v := range delta {
		d[k] = v
	}
	choice := map[string]any{"index": float64(0), "delta": d}
	if finish != "" {
		choice["finish_reason"] = finish
	}
	return envelope(model, "chat.completion.chunk", choice, nil)
}

// inStreamError converts a top-level Gemini error object inside a 200 payload or SSE frame into a StreamError.
func inStreamError(event map[string]any) error {
	rawErr, ok := event["error"]
	if !ok || rawErr == nil {
		return nil
	}
	inner, isMap := rawErr.(map[string]any)
	if isMap && len(inner) == 0 {
		return nil
	}
	if !isMap {
		text := strings.TrimSpace(fmt.Sprint(rawErr))
		if text == "" {
			return nil
		}
		inner = map[string]any{"message": text}
	}
	status := transport.PayloadStatus(event)
	raw, _ := json.Marshal(event)
	return &transport.StreamError{Status: status, Body: transport.ErrorBody(inner, status), Text: string(raw)}
}

// translate converts a single Gemini stream event into chat chunks and typed tool-call deltas, or returns a StreamError.
func translate(event map[string]any, model string, s *slots) ([]chat.Chunk, error) {
	if err := inStreamError(event); err != nil {
		return nil, err
	}
	if list, _ := event["candidates"].([]any); len(list) == 0 {
		return nil, blocked(event)
	}
	model = cmp.Or(transport.Text(event["modelVersion"]), model)
	cand := candidate(event)
	content, _ := cand["content"].(map[string]any)
	partList, _ := content["parts"].([]any)
	var out []chat.Chunk
	for _, p := range partList {
		part, ok := p.(map[string]any)
		if !ok {
			continue
		}
		text, isText := part["text"].(string)
		if thought, _ := part["thought"].(bool); isText && thought {
			out = append(out, chat.Chunk{Body: chunk(model, map[string]any{"reasoning": text, "reasoning_content": text}, "")})
			if sig := transport.Text(part["thoughtSignature"]); sig != "" && s.thoughts {
				out = append(out, chat.Chunk{Body: chunk(model, map[string]any{"extra_content": extraOf(part)}, "")})
			}
			continue
		}
		if text != "" {
			out = append(out, chat.Chunk{Body: chunk(model, map[string]any{"content": text}, "")})
		}
		if sig := transport.Text(part["thoughtSignature"]); sig != "" && part["functionCall"] == nil {
			out = append(out, chat.Chunk{Body: chunk(model, map[string]any{"extra_content": extraOf(part)}, "")})
		}
		fc, _ := part["functionCall"].(map[string]any)
		if fc == nil || transport.Text(fc["name"]) == "" && !s.hasContinuing() {
			continue
		}
		key, sl := s.of(fc)
		name := transport.Text(fc["name"])
		if name == "" && sl != nil {
			name = sl.name
		}
		if name == "" {
			continue
		}
		existed := sl != nil
		if sl == nil {
			sl = &slot{index: len(s.keys), id: newCallID(fc), name: name, parsed: map[string]any{}, openStrings: map[string]bool{}}
			s.set(key, sl)
		} else if name != "" {
			sl.name = name
		}
		_, hasArgs := fc["args"]
		partialList, hasPartial := fc["partialArgs"].([]any)
		willContinue, _ := fc["willContinue"].(bool)
		var args string
		switch {
		case hasArgs:
			clear(sl.openStrings)
			if given, isObject := fc["args"].(map[string]any); isObject {
				if declared, ok := s.placed[sl.name]; ok {
					given = schema.Unplaced(declared, given)
				}
				sl.parsed = maps.Clone(given)
				args = marshalArgs(given)
			} else {
				args = callArguments(fc)
			}
			sl.continuing = willContinue
		case hasPartial:
			for _, entry := range partialList {
				if err := sl.applyPartial(entry); err != nil {
					return nil, err
				}
			}
			merged := sl.parsed
			if declared, ok := s.placed[sl.name]; ok {
				merged = schema.Unplaced(declared, merged)
			}
			args = marshalArgs(merged)
			sl.continuing = willContinue || len(sl.openStrings) > 0
		default:
			if !willContinue {
				clear(sl.openStrings)
			}
			if len(sl.parsed) > 0 {
				merged := sl.parsed
				if declared, ok := s.placed[sl.name]; ok {
					merged = schema.Unplaced(declared, merged)
				}
				args = marshalArgs(merged)
			} else {
				args = cmp.Or(sl.last, "{}")
			}
			sl.continuing = willContinue
		}
		sl.last = args
		out = append(out, chat.Chunk{
			Body: chunk(model, nil, ""),
			ToolCalls: []chat.ToolDelta{{
				Index:     sl.index,
				ID:        sl.id,
				Name:      sl.name,
				Arguments: args,
				Replace:   existed,
				Extra:     extraOf(part),
			}},
		})
	}
	if raw := transport.Text(cand["finishReason"]); raw != "" {
		upper := strings.ToUpper(raw)
		finish := "stop"
		switch {
		case upper == "MAX_TOKENS" || s.hasContinuing():
			finish = "length"
		case len(s.keys) > 0:
			finish = "tool_calls"
		default:
			if mapped, ok := finishReasons(upper); ok {
				finish = mapped
			}
		}
		last := chunk(model, nil, finish)
		if meta, ok := event["usageMetadata"].(map[string]any); ok && len(meta) > 0 {
			last["usage"] = usage(meta)
		}
		out = append(out, chat.Chunk{Body: last})
	}
	return out, nil
}

// blocked returns a StreamError if promptFeedback reports a blockReason.
func blocked(event map[string]any) error {
	feedback, _ := event["promptFeedback"].(map[string]any)
	reason := strings.TrimSpace(transport.Text(feedback["blockReason"]))
	if reason == "" {
		return nil
	}
	message := "Provider safety filter blocked the prompt (" + reason + ")"
	if said := strings.TrimSpace(transport.Text(feedback["blockReasonMessage"])); said != "" {
		message += ": " + said
	}
	return &transport.StreamError{Body: transport.ErrorBody(map[string]any{"code": transport.CodePromptBlocked, "message": strs.Full(message)}, 0)}
}

// hopCounts lists usageMetadata keys summed across continuation hops.
var hopCounts = []string{"promptTokenCount", "cachedContentTokenCount", "candidatesTokenCount", "thoughtsTokenCount", "toolUsePromptTokenCount",
	"totalTokenCount"}

// hopTokens is the approximate output token chunk size per continuation hop.
const hopTokens = 32768

// maxHops computes the maximum continuation hops allowed for the request's maxOutputTokens.
func maxHops(request map[string]any) int {
	generation, _ := request["generationConfig"].(map[string]any)
	n, _ := whole(generation["maxOutputTokens"])
	return max(1, int(math.Ceil(float64(n)/hopTokens))) + 1
}

// continuation returns the continuationToken when finishReason is CONTINUATION.
func continuation(payload map[string]any) string {
	cand := candidate(payload)
	if token := transport.Text(cand["continuationToken"]); strings.EqualFold(transport.Text(cand["finishReason"]), "CONTINUATION") && token != "" {
		return token
	}
	return ""
}

func mergeUsage(hops []map[string]any) map[string]any {
	merged := map[string]any{}
	for _, key := range hopCounts {
		present, sum := false, 0
		for _, h := range hops {
			if _, ok := h[key]; ok {
				present = true
			}
			sum += count(h, key)
		}
		if present {
			merged[key] = float64(sum)
		}
	}
	return merged
}

// split separates a continuation token from an event and merges accumulated hop usage on the final event.
func split(event map[string]any, hops *[]map[string]any) (map[string]any, string) {
	cand := candidate(event)
	if token := continuation(event); token != "" {
		meta, _ := event["usageMetadata"].(map[string]any)
		*hops = append(*hops, meta)
		trimmed := map[string]any{}
		for k, v := range cand {
			if k != "finishReason" && k != "continuationToken" {
				trimmed[k] = v
			}
		}
		out := map[string]any{}
		for k, v := range event {
			if k != "usageMetadata" {
				out[k] = v
			}
		}
		out["candidates"] = []any{trimmed}
		return out, token
	}
	if transport.Text(cand["finishReason"]) != "" {
		if len(*hops) > 0 {
			meta, _ := event["usageMetadata"].(map[string]any)
			out := map[string]any{}
			for k, v := range event {
				out[k] = v
			}
			out["usageMetadata"] = mergeUsage(append(slices.Clone(*hops), meta))
			return out, ""
		}
		return event, ""
	}
	return event, transport.Text(cand["continuationToken"])
}

// standIns indexes declared tool parameter schemas by tool name.
func standIns(request map[string]any) map[string]map[string]any {
	tools, _ := request["tools"].([]any)
	placed := map[string]map[string]any{}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		decls, _ := tool["functionDeclarations"].([]any)
		for _, d := range decls {
			decl, _ := d.(map[string]any)
			if params, ok := decl["parameters"].(map[string]any); ok {
				placed[transport.Text(decl["name"])] = params
			}
		}
	}
	return placed
}
