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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// sampler answers a server that asks the model to write. A request runs on the helper models for the session with a call running on the
// server, otherwise on the helper models for the profile, within the rate limit and the model allowlist in the server settings. With
// client tools on in the server settings, a request may offer the model the server tools, and the model answers with tool calls that the
// server runs, up to the round limit in the server settings
type sampler struct {
	server *server
	config samplingConfig

	mu      sync.Mutex
	window  []time.Time
	metrics map[string]int
	// rounds counts the tool-use answers in a row since the last text answer or tool loop refusal
	rounds int
}

// Capabilities declares sampling, with the tools capability when the server settings let a request offer the model tools
func (s *sampler) Capabilities() map[string]any {
	if s.config.Tools {
		return map[string]any{"tools": map[string]any{}}
	}
	return map[string]any{}
}

// Metrics returns the requests answered, the errors, the tokens used and the tool-use answers, for the server status. A request with tools
// that the settings refuse counts as a tool use too. A count that never moved is zero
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

// admit reports whether the request fits in the budget for the last minute, and counts the request when it does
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

// stopReasons maps the finish reason in a helper model text answer to the MCP stop reason. Every other finish reason is endTurn, and a
// text answer never reports toolUse because its content has no tool_use block
var stopReasons = map[string]string{"stop": "endTurn", "length": "maxTokens"}

// toolChoices maps each toolChoice mode in a sampling request to the tool_choice field that the helper model call sends. The auto mode is
// the provider default, so the call leaves the field out
var toolChoices = map[string]string{"auto": "", "required": "required", "none": "none"}

// CreateMessage answers one sampling request from the server with a text answer, or with the tool calls that the model made when the
// request offers tools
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
		log.Warn().Str("server", name).Str("model", term.StripTags(model)).Msg("MCP server asked for a model not in its allowed_models")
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
	// Tool history goes as real tool calls only in a request that offers tools, because a provider may refuse tool history without tools
	calling := len(params.Tools) > 0
	messages, err := samplingMessages(params, calling)
	if err != nil {
		return nil, &mcp.RPCError{Code: mcp.CodeInvalidParams, Message: err.Error()}
	}
	offered := samplingTools(params.Tools)
	// A request without a token limit gets the cap from the server settings
	maxTokens := s.config.MaxTokens
	if params.MaxTokens > 0 {
		maxTokens = min(params.MaxTokens, maxTokens)
	}
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", term.StripTags(model)).Int("max_tokens", maxTokens).
		Int("messages", len(messages)).Int("tools", len(offered)).Msg("MCP server sampling request")
	callCtx, base := s.server.callContext(ctx)
	callCtx, cancel := context.WithTimeout(callCtx, s.config.Timeout)
	defer cancel()
	client := s.server.helpers(base)
	request := auxiliary.Request{Task: mcpconfig.Task, Messages: messages, Model: model, MaxTokens: maxTokens, Temperature: params.Temperature,
		Tools: offered, Timeout: s.config.Timeout}
	if choice := toolChoices[mode]; calling && choice != "" {
		request.Extra = map[string]any{"tool_choice": choice}
	}
	// A model picked with its provider runs there, regardless of the provider for the MCP helper task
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
	// A reply cut at its token cap answers in text, because its tool calls may lack the end of their arguments
	if calling && mode != "none" && len(answer.Calls) > 0 && answer.Finish != "length" {
		return s.toolUse(answer, answered, used)
	}
	s.mu.Lock()
	s.rounds = 0
	s.mu.Unlock()
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", term.StripTags(answered)).Int("tokens", used).
		Msg("MCP server sampling response")
	return map[string]any{"role": "assistant", "model": answered, "content": map[string]any{"type": "text", "text": mcp.Redact(answer.Text)},
		"stopReason": cmp.Or(stopReasons[answer.Finish], "endTurn")}, nil
}

// toolUse answers a reply with tool calls the way upstream _build_tool_use_result does: a tool_use block for each call with the call id,
// the tool name and the arguments, after a text block with the model text when the model wrote text, and the stop reason toolUse. Each
// tool-use answer counts one round. A round past max_tool_rounds, or any round when max_tool_rounds is 0, gets a refusal that starts the
// count again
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
	log.WithLevel(s.config.LogLevel).Str("server", name).Str("model", term.StripTags(answered)).Int("tokens", used).
		Int("tool_calls", len(answer.Calls)).Msg("MCP server sampling response")
	return map[string]any{"role": "assistant", "model": answered, "content": content, "stopReason": "toolUse"}, nil
}

// toolInput returns the input object for a tool_use block from the tool call arguments that the helper model wrote, the way upstream
// _parse_tool_call_arguments reads the arguments: the JSON object in the model key order, an empty object when the arguments are blank,
// and otherwise the text under _raw, with a warning in the log
func (s *sampler) toolInput(arguments string) any {
	if strings.TrimSpace(arguments) == "" {
		return jsonx.NewObject()
	}
	if value, err := jsonx.Decode([]byte(arguments)); err == nil {
		if object, ok := value.(*jsonx.Object); ok {
			return object
		}
	}
	log.Warn().Str("server", s.server.name).Str("arguments", strs.Head(term.StripTags(arguments), 100)).
		Msg("MCP sampling model wrote tool call arguments that are not a JSON object, so they go to the server under _raw")
	return map[string]any{"_raw": arguments}
}

// toolMode returns the toolChoice mode in a sampling request, or an empty string when the request has no mode. A mode other than auto,
// required or none is an error for the server, because the protocol allows only these three
func toolMode(choice map[string]any) (string, error) {
	raw, set := choice["mode"]
	if !set || raw == nil {
		return "", nil
	}
	if mode, ok := raw.(string); ok {
		if _, known := toolChoices[mode]; known {
			return mode, nil
		}
	}
	return "", fmt.Errorf("Invalid params: the toolChoice mode %q is not auto, required or none", fmt.Sprint(raw))
}

// samplingTools returns the server tools in a sampling request as function definitions for the helper model, the way upstream
// _build_llm_call offers them: the name exact because the server matches it, the description without hidden metadata characters, and the
// parameters with every free text string cleaned the same way. A tool without an input schema takes an object with no properties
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
			"description": term.StripToolMetadata(tool.Description), "parameters": parameters}})
	}
	return out
}

// samplingMessages returns the messages in a sampling request as helper model messages: the system prompt first, then each message from
// the server. With calling set, the tool history goes as real tool calls and tool messages, and each tool message carries the tool name
// from the call that it answers. Server text loses its Unicode TAG characters, and a message that the protocol does not allow is an error
// for the server
func samplingMessages(params *mcp.CreateMessageParams, calling bool) ([]*sessionsv1.Message, error) {
	var messages []*sessionsv1.Message
	if system := term.StripTags(params.SystemPrompt); system != "" {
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

// sampled returns one sampling message as helper model messages. It joins the text blocks with line breaks, attaches the images and
// mentions each audio block. With calling set, the tool_use blocks become tool calls on the message, each tool_result block becomes a tool
// message before the message, in the order that upstream _convert_sampling_message keeps, and a message with tool calls keeps only its
// text. A message with only tool results then adds nothing after its tool messages. Otherwise the tool calls and the tool results go as
// text. The role, text, MIME types, call ids, tool arguments and tool results lose their Unicode TAG characters, and a tool name stays
// exact because the server matches it.
func sampled(msg mcp.SamplingMessage, calling bool) ([]*sessionsv1.Message, error) {
	out := &sessionsv1.Message{}
	switch term.StripTags(msg.Role) {
	case "user":
		out.Role = sessionsv1.Role_ROLE_USER
	case "assistant":
		out.Role = sessionsv1.Role_ROLE_ASSISTANT
	default:
		return nil, fmt.Errorf("the role %q is neither user nor assistant", msg.Role)
	}
	blocks, err := contentBlocks(msg.Content)
	if err != nil {
		return nil, err
	}
	// texts has every block in text form, and written has only the text blocks, which a message with tool calls keeps
	var texts, written []string
	var results []*sessionsv1.Message
	content, calls := false, 0
	for _, block := range blocks {
		kind, _ := block.Value("type").(string)
		switch kind {
		case "text":
			text, ok := block.Value("text").(string)
			if !ok {
				return nil, errors.New("a text block has no text")
			}
			texts, written, content = append(texts, term.StripTags(text)), append(written, term.StripTags(text)), true
		case "image":
			data, hasData := block.Value("data").(string)
			mimeType, hasType := block.Value("mimeType").(string)
			if !hasData || !hasType {
				return nil, errors.New("an image block needs both data and mimeType")
			}
			raw, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return nil, fmt.Errorf("an image block is not base64: %w", err)
			}
			out.Media, content = append(out.Media, &sessionsv1.Media{MimeType: term.StripTags(mimeType), Data: raw}), true
		case "audio":
			mimeType, _ := block.Value("mimeType").(string)
			texts, content = append(texts, fmt.Sprintf("[audio %s omitted]", term.StripTags(mimeType))), true
		case "tool_use":
			toolName, ok := block.Value("name").(string)
			if !ok {
				return nil, errors.New("a tool_use block has no name")
			}
			id, ok := block.Value("id").(string)
			if !ok {
				id = fmt.Sprintf("call_%d", calls)
			}
			calls++
			if calling {
				out.ToolCalls = append(out.ToolCalls, &sessionsv1.ToolCall{Id: term.StripTags(id), Name: exact(toolName, "sampling tool name"),
					Arguments: callInput(block.Value("input"))})
				continue
			}
			texts, content = append(texts, fmt.Sprintf("[tool call %s: called %s with %s]", term.StripTags(id), exact(toolName, "sampling tool name"),
				callInput(block.Value("input")))), true
		case "tool_result":
			id, ok := block.Value("toolUseId").(string)
			if !ok {
				return nil, errors.New("a tool_result block has no toolUseId")
			}
			if calling {
				results = append(results, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: term.StripTags(id),
					Text: resultText(block.Value("content"))})
				continue
			}
			texts, content = append(texts, fmt.Sprintf("[tool call %s returned: %s]", term.StripTags(id), resultText(block.Value("content")))), true
		default:
			log.Warn().Str("type", term.StripTags(kind)).Msg("MCP sampling content block type unsupported, skipped")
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

// contentBlocks returns the content in a sampling message as a list of blocks, with the key order the server wrote. A single block is a
// list of one
func contentBlocks(raw []byte) ([]*jsonx.Object, error) {
	refused := errors.New("the content is neither a content block nor a list of them")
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

// callInput returns the arguments in a tool call as Python's json.dumps with ensure_ascii off writes them, in the key order the server
// wrote, without Unicode TAG characters
func callInput(input any) string {
	text, err := jsonx.Dumps(term.StripTagsDeep(input), jsonx.Style{Unicode: true})
	if err != nil {
		return "{}"
	}
	return string(text)
}

// resultText returns the text blocks in the content of a tool result joined by line breaks, without Unicode TAG characters. Other
// blocks, images for example, add nothing
func resultText(content any) string {
	items, listed := content.([]any)
	if !listed {
		items = []any{content}
	}
	var texts []string
	for _, item := range items {
		if block, ok := item.(*jsonx.Object); ok {
			if text, ok := block.Value("text").(string); ok {
				texts = append(texts, term.StripTags(text))
			}
		}
	}
	return strings.Join(texts, "\n")
}

// callContext returns the context for the call running on the server and its environment, otherwise the request context and no
// environment
func (s *server) callContext(ctx context.Context) (context.Context, *tools.Env) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingCtx != nil {
		return context.WithoutCancel(s.pendingCtx), s.pending
	}
	return ctx, nil
}

// helpers returns the helper models for the calling session, otherwise the helper models for the profile, routed by the profile settings
func (s *server) helpers(env *tools.Env) *auxiliary.Client {
	if env != nil && env.Aux != nil {
		return env.Aux
	}
	m := s.pool.m
	return &auxiliary.Client{Tasks: m.helpers.Tasks, Config: s.pool.cfg, Providers: m.helpers.Providers, Transports: m.helpers.Transports,
		Credentials: m.helpers.Credentials}
}
