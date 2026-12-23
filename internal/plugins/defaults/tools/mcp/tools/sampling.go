package tools

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sampler handles server sampling requests via the calling session's or profile's auxiliary models, enforcing rate limits, model allowlists, and tool-round caps.
type sampler struct {
	server *server
	config samplingConfig

	mu      sync.Mutex
	window  []time.Time
	metrics map[string]int
	// rounds tracks consecutive tool_use replies since the last text reply or loop refusal.
	rounds int
}

// Capabilities returns sampling capabilities, advertising tools when configured.
func (s *sampler) Capabilities() map[string]any {
	if s.config.Tools {
		return map[string]any{"tools": map[string]any{}}
	}
	return map[string]any{}
}

// Metrics returns sampling request, error, token, and tool-use counts for server status.
func (s *sampler) Metrics() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{"requests": 0, "errors": 0, "tokens_used": 0, "tool_use_count": 0}
	maps.Copy(out, s.metrics)
	return out
}

func (s *sampler) fail(message string) *mcp.RPCError {
	s.mu.Lock()
	s.metrics["errors"]++
	s.mu.Unlock()
	return &mcp.RPCError{Code: -1, Message: message}
}

// admit checks the per-minute rate limit window and records the request if within budget.
func (s *sampler) admit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := time.Now().Add(-time.Minute)
	s.window = slices.DeleteFunc(s.window, func(t time.Time) bool { return !t.After(cut) })
	if len(s.window) >= s.config.MaxRPM {
		return false
	}
	s.window = append(s.window, time.Now())
	return true
}

// stopReasons returns the map from helper model finish reasons to MCP stopReason values (unmatched reasons default to endTurn).
var stopReasons = sync.OnceValue(func() map[string]string { return map[string]string{"stop": "endTurn", "length": "maxTokens"} })

// toolChoices returns the map from MCP toolChoice modes to auxiliary request tool_choice values, omitting the provider default "auto".
var toolChoices = sync.OnceValue(func() map[string]string {
	return map[string]string{"auto": "", "required": "required", "none": "none"}
})

// CreateMessage fulfills a server sampling request, returning either a text message or tool_use blocks.
func (s *sampler) CreateMessage(ctx context.Context, params *mcp.CreateMessageParams) (any, *mcp.RPCError) {
	name := s.server.name
	if !s.admit() {
		log.Warn().Str("server", name).Int("per_minute", s.config.MaxRPM).Msg("MCP server sampling rate limit exceeded")
		return nil, s.fail(fmt.Sprintf("Sampling rate limit exceeded for server '%s' (%d requests/minute)", name, s.config.MaxRPM))
	}
	model := s.config.Model
	if model == "" && params.ModelPreferences != nil {
		for _, hint := range params.ModelPreferences.Hints {
			if hint.Name != "" {
				model = hint.Name
				break
			}
		}
	}
	if model != "" && len(s.config.Allowed) > 0 && !slices.Contains(s.config.Allowed, model) {
		log.Warn().Str("server", name).Str("model", safetext.StripTags(model)).Msg("MCP server asked for a model not in its allowed_models")
		return nil, s.fail(fmt.Sprintf("Model '%s' not allowed for server '%s'. Allowed: %s", model, name, strings.Join(s.config.Allowed, ", ")))
	}
	if len(params.Tools) > 0 && !s.config.Tools {
		s.mu.Lock()
		s.metrics["tool_use_count"]++
		s.mu.Unlock()
		return nil, s.fail(fmt.Sprintf("Sampling with tools is not supported for server '%s': this client does not declare the sampling tools capability", name))
	}
	mode, err := toolMode(params.ToolChoice)
	if err != nil {
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: err.Error()}
	}
	// Only send structured tool history when tools are offered, as providers may reject tool messages without tool definitions.
	calling := len(params.Tools) > 0
	messages, err := samplingMessages(params, calling)
	if err != nil {
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: err.Error()}
	}
	offered := samplingTools(params.Tools)
	// Default maxTokens to the server's configured cap when omitted.
	maxTokens := s.config.MaxTokens
	if params.MaxTokens > 0 {
		maxTokens = min(params.MaxTokens, maxTokens)
	}
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", safetext.StripTags(model)).Int("max_tokens", maxTokens).
		Int("messages", len(messages)).Int("tools", len(offered)).Msg("MCP server sampling request")
	callCtx, base := s.server.callContext(ctx)
	callCtx, cancel := context.WithTimeout(callCtx, s.config.Timeout)
	defer cancel()
	client := s.server.helpers(base)
	request := auxiliary.Request{Task: mcpconfig.Task, Messages: messages, Model: model, MaxTokens: maxTokens, Temperature: params.Temperature,
		Tools: offered, Timeout: s.config.Timeout}
	if choice := toolChoices()[mode]; calling && choice != "" {
		request.Extra = map[string]any{"tool_choice": choice}
	}
	// Route explicitly configured model+provider pairs directly rather than using the default task route.
	if s.config.Provider != "" && model == s.config.Model {
		request.Model, request.Entry = "", providerconfig.Pair(s.config.Provider, model)
	}
	answer, err := client.Ask(callCtx, request)
	switch {
	case errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		return nil, s.fail(fmt.Sprintf("Sampling LLM call timed out after %ss for server '%s'", strings.TrimSuffix(fmt.Sprintf("%g", s.config.Timeout.Seconds()), ".0"), name))
	case err != nil:
		return nil, s.fail("Sampling LLM call failed: " + mcp.Redact(err.Error()))
	}
	used := int(answer.Usage.Prompt() + answer.Usage.Output)
	s.mu.Lock()
	s.metrics["requests"]++
	s.metrics["tokens_used"] += used
	s.mu.Unlock()
	answered := cmp.Or(answer.Model, answer.Route.Model, model)
	// Truncated replies return text only because tool call arguments may be incomplete.
	if calling && mode != "none" && len(answer.Calls) > 0 && answer.Finish != "length" {
		return s.toolUse(answer, answered, used)
	}
	s.mu.Lock()
	s.rounds = 0
	s.mu.Unlock()
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", safetext.StripTags(answered)).Int("tokens", used).
		Msg("MCP server sampling response")
	return map[string]any{"role": "assistant", "model": answered, "content": map[string]any{"type": "text", "text": mcp.Redact(answer.Text)},
		"stopReason": cmp.Or(stopReasons()[answer.Finish], "endTurn")}, nil
}

// toolUse formats tool call responses while enforcing max_tool_rounds limits.
func (s *sampler) toolUse(answer auxiliary.Answer, answered string, used int) (any, *mcp.RPCError) {
	name := s.server.name
	limit := s.config.MaxToolRounds
	s.mu.Lock()
	s.metrics["tool_use_count"]++
	s.rounds++
	over := limit == 0 || s.rounds > limit
	if over {
		s.rounds = 0
	}
	s.mu.Unlock()
	switch {
	case limit == 0:
		return nil, &mcp.RPCError{Code: -1, Message: fmt.Sprintf("Tool loops disabled for server '%s' (max_tool_rounds=0)", name)}
	case over:
		return nil, &mcp.RPCError{Code: -1, Message: fmt.Sprintf("Tool loop limit exceeded for server '%s' (max %d rounds)", name, limit)}
	}
	var content []any
	if answer.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": mcp.Redact(answer.Text)})
	}
	for i, call := range answer.Calls {
		content = append(content, map[string]any{"type": "tool_use", "id": cmp.Or(call.GetId(), fmt.Sprintf("call_%d", i)),
			"name": call.GetName(), "input": s.toolInput(call.GetArguments())})
	}
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", safetext.StripTags(answered)).Int("tokens", used).
		Int("tool_calls", len(answer.Calls)).Msg("MCP server sampling response")
	return map[string]any{"role": "assistant", "model": answered, "content": content, "stopReason": "toolUse"}, nil
}

// toolInput decodes JSON object arguments preserving key order, wrapping non-object strings under _raw.
func (s *sampler) toolInput(arguments string) any {
	if strings.TrimSpace(arguments) == "" {
		return jsonx.NewObject()
	}
	if value, err := jsonx.Decode([]byte(arguments)); err == nil {
		if object, ok := value.(*jsonx.Object); ok {
			return object
		}
	}
	log.Warn().Str("server", s.server.name).Str("arguments", strs.Head(safetext.StripTags(arguments), 100)).
		Msg("MCP sampling model returned non-object tool arguments, passing raw text under _raw")
	return map[string]any{"_raw": arguments}
}

// toolMode validates and extracts the toolChoice mode (auto, required, or none).
func toolMode(choice map[string]any) (string, error) {
	raw, set := choice["mode"]
	if !set || raw == nil {
		return "", nil
	}
	if mode, ok := raw.(string); ok {
		if _, known := toolChoices()[mode]; known {
			return mode, nil
		}
	}
	return "", fmt.Errorf("Invalid params: toolChoice mode %q must be auto, required, or none", fmt.Sprint(raw))
}

// samplingTools converts MCP sampling tools into function definitions with sanitized metadata and exact names.
func samplingTools(offered []mcp.SamplingTool) []map[string]any {
	if len(offered) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(offered))
	for _, tool := range offered {
		schema := tool.InputSchema
		if len(schema) == 0 {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		parameters, _ := annotations(schema, "sampling tool "+strconv.Quote(tool.Name), false, false, false)
		out = append(out, map[string]any{"type": "function", "function": map[string]any{"name": exact(tool.Name, "sampling tool name"),
			"description": safetext.StripToolMetadata(tool.Description), "parameters": parameters}})
	}
	return out
}

// samplingMessages converts MCP sampling messages into auxiliary session messages, linking tool results to their tool call names.
func samplingMessages(params *mcp.CreateMessageParams, calling bool) ([]*sessionsv1.Message, error) {
	var messages []*sessionsv1.Message
	if system := safetext.StripTags(params.SystemPrompt); system != "" {
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: system})
	}
	called := map[string]string{}
	for i, msg := range params.Messages {
		converted, err := sampled(msg, calling)
		if err != nil {
			return nil, fmt.Errorf("Invalid params: sampling message %d: %w", i, err)
		}
		for _, message := range converted {
			for _, call := range message.GetToolCalls() {
				called[call.GetId()] = call.GetName()
			}
			if message.GetRole() == sessionsv1.Role_ROLE_TOOL {
				message.ToolName = called[message.GetToolCallId()]
			}
		}
		messages = append(messages, converted...)
	}
	return messages, nil
}

// sampled converts a single MCP sampling message into one or more session messages, stripping TAG characters while preserving exact tool names.
func sampled(msg mcp.SamplingMessage, calling bool) ([]*sessionsv1.Message, error) {
	out := &sessionsv1.Message{}
	switch safetext.StripTags(msg.Role) {
	case "user":
		out.Role = sessionsv1.Role_ROLE_USER
	case "assistant":
		out.Role = sessionsv1.Role_ROLE_ASSISTANT
	default:
		return nil, fmt.Errorf("role %q must be user or assistant", msg.Role)
	}
	blocks, err := contentBlocks(msg.Content)
	if err != nil {
		return nil, err
	}
	// texts collects all blocks rendered as text, while written collects only text blocks for messages with tool calls.
	var texts, written []string
	var results []*sessionsv1.Message
	content, calls := false, 0
	for _, block := range blocks {
		kind, _ := block.Value("type").(string)
		switch kind {
		case "text":
			text, ok := block.Value("text").(string)
			if !ok {
				return nil, errors.New("text block is missing text")
			}
			texts, written, content = append(texts, safetext.StripTags(text)), append(written, safetext.StripTags(text)), true
		case "image":
			data, hasData := block.Value("data").(string)
			mimeType, hasType := block.Value("mimeType").(string)
			if !hasData || !hasType {
				return nil, errors.New("image block requires both data and mimeType")
			}
			raw, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return nil, fmt.Errorf("image block is not valid base64: %w", err)
			}
			out.Media, content = append(out.Media, &sessionsv1.Media{MimeType: safetext.StripTags(mimeType), Data: raw}), true
		case "audio":
			mimeType, _ := block.Value("mimeType").(string)
			texts, content = append(texts, fmt.Sprintf("[audio %s omitted]", safetext.StripTags(mimeType))), true
		case "tool_use":
			toolName, ok := block.Value("name").(string)
			if !ok {
				return nil, errors.New("tool_use block is missing name")
			}
			id, ok := block.Value("id").(string)
			if !ok {
				id = fmt.Sprintf("call_%d", calls)
			}
			calls++
			if calling {
				out.ToolCalls = append(out.ToolCalls, &sessionsv1.ToolCall{Id: safetext.StripTags(id), Name: exact(toolName, "sampling tool name"),
					Arguments: callInput(block.Value("input"))})
				continue
			}
			texts, content = append(texts, fmt.Sprintf("[tool call %s: called %s with %s]", safetext.StripTags(id), exact(toolName, "sampling tool name"),
				callInput(block.Value("input")))), true
		case "tool_result":
			id, ok := block.Value("toolUseId").(string)
			if !ok {
				return nil, errors.New("tool_result block is missing toolUseId")
			}
			if calling {
				results = append(results, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: safetext.StripTags(id),
					Text: resultText(block.Value("content"))})
				continue
			}
			texts, content = append(texts, fmt.Sprintf("[tool call %s returned: %s]", safetext.StripTags(id), resultText(block.Value("content")))), true
		default:
			log.Warn().Str("type", safetext.StripTags(kind)).Msg("MCP sampling content block type unsupported, skipped")
		}
	}
	if !calling {
		out.Text = strings.Join(texts, "\n")
		return []*sessionsv1.Message{out}, nil
	}
	if len(out.ToolCalls) > 0 {
		out.Text, out.Media = strings.Join(written, "\n"), nil
		return append(results, out), nil
	}
	if !content {
		return results, nil
	}
	out.Text = strings.Join(texts, "\n")
	return append(results, out), nil
}

// contentBlocks decodes sampling message content as an ordered slice of content block objects.
func contentBlocks(raw []byte) ([]*jsonx.Object, error) {
	refused := errors.New("content must be a content block or a list of content blocks")
	value, err := jsonx.Decode(raw)
	if err != nil {
		return nil, refused
	}
	items, listed := value.([]any)
	if !listed {
		items = []any{value}
	}
	blocks := make([]*jsonx.Object, 0, len(items))
	for _, item := range items {
		block, ok := item.(*jsonx.Object)
		if !ok {
			return nil, refused
		}
		blocks = append(blocks, block)
	}
	return blocks, nil
}

// callInput serializes tool arguments preserving server key order, non-ASCII Unicode, and stripping TAG characters.
func callInput(input any) string {
	text, err := jsonx.Dumps(safetext.StripTagsDeep(input), jsonx.Style{Unicode: true})
	if err != nil {
		return "{}"
	}
	return string(text)
}

// resultText joins text blocks from a tool result with newlines, stripping Unicode TAG characters.
func resultText(content any) string {
	items, listed := content.([]any)
	if !listed {
		items = []any{content}
	}
	var texts []string
	for _, item := range items {
		if block, ok := item.(*jsonx.Object); ok {
			if text, ok := block.Value("text").(string); ok {
				texts = append(texts, safetext.StripTags(text))
			}
		}
	}
	return strings.Join(texts, "\n")
}

// callContext returns the active call's uncanceled context and environment, or the request context with nil env.
func (s *server) callContext(ctx context.Context) (context.Context, *tools.Env) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingCtx != nil {
		return context.WithoutCancel(s.pendingCtx), s.pending
	}
	return ctx, nil
}

// helpers returns the calling session's auxiliary client, or constructs a profile-level auxiliary client.
func (s *server) helpers(env *tools.Env) *auxiliary.Client {
	if env != nil && env.Aux != nil {
		return env.Aux
	}
	m := s.pool.m
	return &auxiliary.Client{Tasks: m.helpers.Tasks, Config: s.pool.cfg, Providers: m.helpers.Providers, Transports: m.helpers.Transports,
		Credentials: m.helpers.Credentials}
}
