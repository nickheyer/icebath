package transport

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/anthropicmessages/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Carrier the Bedrock Converse wire keeps its replies under, which turns the same provider made through it are replayed from
const converseCarrier = string(provider.ModeBedrockConverse)

// Record of the model a Bedrock Converse turn was made by, among the turn's details
const issuerRecord = "bedrock.native_assistant"

// What a reply carried beside its text and calls that is replayed with it: its thinking blocks, and every block in its order when signed
// thinking came with a tool call
type carried struct {
	Details []any `json:"details,omitempty"`
	Blocks  []any `json:"blocks,omitempty"`
	// Provider that returned the blocks, which they are replayed to alone
	Issuer string `json:"issuer,omitempty"`
}

// One request shaped for the endpoint
type prepared struct {
	request *provider.Request
	route   provider.Route
	call    *provider.Call
	spec    provider.Spec
	where   string
	model   string
	body    map[string]any
	header  http.Header
	betas   []string
	// How the credential is sent: api_key, bearer, oauth for a Claude subscription, kimi for Kimi's coding endpoint, empty off the API
	style string
	// The request signs in with a Claude subscription, its tools under their wire names
	subscription bool
	// Names of the tools the request offers, which tool calls of a subscription reply are mapped back onto
	known map[string]bool
	// Tools sent under other names, by the name sent
	aliases map[string]string
	// Thinking blocks the request replays, by their fingerprints
	thinking    []string
	bedrockBase string
	tokens      int
	limits      transport.Limits
	refused     transport.Refused
	settings    config.View
	// What is known of the model, and where the request's replies and refusals teach about it
	knowledge *transport.Model
	fast      bool
	// The request goes to the fast deployment of its model, as Microsoft Foundry serves fast mode
	deployed bool
}

// Kind of the route as its provider has it, its settings resolved, otherwise as its plugin registers it
func (c *client) kind(cfg *config.Config) provider.Spec {
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// Builds the body and headers of one request from what is known of its model: known when it is built again after a refusal taught
// something, otherwise what the models host knows now
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	cfg := cmp.Or(request.Config, c.r.config)
	spec := c.kind(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	model := cmp.Or(strings.TrimSpace(request.Model), c.route.Model)
	where := platform(c.route)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, model)
	}
	p := &prepared{request: request, route: c.route, spec: spec, where: where, settings: settings, known: map[string]bool{},
		bedrockBase: cfg.GetString(anthropicconfig.BedrockBaseURL), knowledge: known}
	p.call = &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts}
	p.style = authStyle(c.route, where)
	p.subscription = p.style == "oauth"

	for _, tool := range request.Tools {
		if function, ok := tool["function"].(map[string]any); ok {
			if name, _ := function["name"].(string); name != "" {
				p.known[name] = true
			}
		}
	}
	caching := c.r.registry.Caching(cfg, request, c.route, known.Facts)
	known.Marked = caching.On
	messages, tools := caching.Plan(c.dicts(request), request.Tools)
	tools, p.aliases = transport.Reserved(tools, spec.ReservedTools)
	if known.Facts.Tools == provider.No {
		tools = nil
	}
	system, converted := convert(messages, known.Facts)
	p.thinking, _ = strip(converted, c.r.rejected.of(request.SessionID), false)
	anthropicTools := convertTools(tools)
	p.model = provider.StripOwn(model, spec.Names()...)

	limit := request.MaxTokens
	switch {
	case spec.OutputCap != nil:
		limit = spec.OutputCap(p.call, limit)
	case limit <= 0 && spec.DefaultMaxTokens > 0:
		limit = spec.DefaultMaxTokens
	}
	if limit <= 0 {
		limit = cfg.GetInt(anthropicconfig.MaxTokens)
	}
	limit = known.OutputCap(limit, defaultOutputLimit)
	if window := c.r.models.Learned(cfg, known.Route()).Window; window > 0 && limit > window {
		limit = max(window-1, 1)
	}
	var toWire func(string) string
	if p.subscription {
		toWire = wireNamer(anthropicTools)
		system = claudeCodeIdentity(system, anthropicTools, converted, toWire)
	}
	wire := make([]any, len(converted))
	for i, m := range converted {
		wire[i] = m
	}
	body := map[string]any{"model": p.model, "messages": wire, "max_tokens": limit}
	if !emptySystem(system) {
		body["system"] = system
	}
	if len(anthropicTools) > 0 {
		list := make([]any, len(anthropicTools))
		for i, t := range anthropicTools {
			if c.buffered(p) {
				t["eager_input_streaming"] = false
			}
			list[i] = t
		}
		body["tools"] = list
		body["tool_choice"] = map[string]any{"type": "auto"}
	}
	maps.Copy(body, provider.AnthropicThinking(known.Facts, p.call.Ask, limit))
	if temperature := spec.Temperature(known.Facts, request.Temperature); temperature != nil {
		if _, set := body["temperature"]; !set {
			body["temperature"] = *temperature
		}
	}
	if format := request.Format; format != nil {
		outputConfig(body)["format"] = map[string]any{"type": "json_schema", "schema": format.Schema}
	}
	headers := c.extra(p, body, request.Extra, toWire)
	p.deployed = deployment(known.Facts, request.Extra)
	if speed, _ := body["speed"].(string); speed == "fast" {
		// Fast mode goes until the provider refused it for the model, which its refusal or its limit of 0 teaches
		p.fast = provider.TierFields(known.Facts, provider.ModeAnthropicMessages, "priority") != nil
		if !p.fast {
			delete(body, "speed")
		}
	}
	if where == direct && provider.BaseHost(c.route.BaseURL) == "api.anthropic.com" && !p.subscription && cfg.GetBool(anthropicconfig.Fallbacks) {
		body["fallbacks"] = "default"
	}
	leaked := []string{}
	for _, field := range []string{"instructions", "input", "store", "parallel_tool_calls"} {
		if _, has := body[field]; has {
			delete(body, field)
			leaked = append(leaked, field)
		}
	}
	if len(leaked) > 0 {
		log.Warn().Msgf("Stripped %s %v from an Anthropic Messages call; the request goes on without them.",
			strs.Count(len(leaked), "Responses-only field"), leaked)
	}
	body = known.Facts.ApplyRefused(body)
	p.body = body
	p.tokens = transport.Tokens(body)
	p.betas = c.betas(p)
	header, err := c.headers(p, cfg, settings, headers)
	if err != nil {
		return nil, err
	}
	p.header = header
	p.limits = transport.Limits{Config: cfg, Settings: settings, Model: model, Local: c.route.Local, Tokens: p.tokens, Deadline: request.Deadline,
		Floor: known.Floor()}
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Classify: request.Classify, Sent: body}
	return p, nil
}

// deployment reports whether the request fields ask for the tier a source lists with a deployment of its own, as Microsoft Foundry serves
// fast mode from a deployment apart from the model's usual one.
func deployment(facts provider.Facts, extra map[string]any) bool {
	mode, ok := facts.TierMode(facts.AskedTier(extra))
	if !ok {
		return false
	}
	deployed, listed := mode.Body["model"]
	return listed && extra["model"] == deployed
}

func emptySystem(system any) bool {
	switch s := system.(type) {
	case nil:
		return true
	case string:
		return s == ""
	case []any:
		return len(s) == 0
	}
	return false
}

func outputConfig(body map[string]any) map[string]any {
	settings, ok := body["output_config"].(map[string]any)
	if !ok {
		settings = map[string]any{}
		body["output_config"] = settings
	}
	return settings
}

// Fields the request puts over the body: its own as they are, those it nests in extra_body, a response_format as the output format, and
// the headers it names. The headers
func (c *client) extra(p *prepared, body map[string]any, extra map[string]any, toWire func(string) string) map[string]string {
	headers := map[string]string{}
	var merge func(fields map[string]any)
	merge = func(fields map[string]any) {
		for key, value := range fields {
			switch key {
			case "extra_body":
				if nested, ok := value.(map[string]any); ok {
					merge(nested)
				}
			case "extra_headers":
				if table, ok := value.(map[string]any); ok {
					for name, v := range table {
						headers[name] = fmt.Sprint(v)
					}
				}
				if table, ok := value.(map[string]string); ok {
					maps.Copy(headers, table)
				}
			case "response_format":
				if format, ok := value.(map[string]any); ok {
					responseFormat(body, format)
				}
			case "tool_choice":
				body[key] = toolChoice(value, toWire)
				if body[key] == nil {
					delete(body, key)
					delete(body, "tools")
				}
			default:
				body[key] = value
			}
		}
	}
	merge(extra)
	return headers
}

// OpenAI response format as the output format
func responseFormat(body map[string]any, format map[string]any) {
	var schema any
	switch format["type"] {
	case "json_schema":
		spec, ok := format["json_schema"].(map[string]any)
		if !ok {
			return
		}
		if schema, ok = spec["schema"]; !ok {
			return
		}
	case "json_object":
		schema = map[string]any{"type": "object"}
	default:
		return
	}
	outputConfig(body)["format"] = map[string]any{"type": "json_schema", "schema": schema}
}

// Tool choice of an OpenAI shaped value: auto, any for required, a forced tool by its wire name. nil for none, which sends no tools
func toolChoice(value any, toWire func(string) string) any {
	choice := ""
	switch v := value.(type) {
	case string:
		choice = v
	case map[string]any:
		switch kind, _ := v["type"].(string); kind {
		case "auto", "required", "none", "any":
			choice = kind
		default:
			if function, ok := v["function"].(map[string]any); ok {
				choice, _ = function["name"].(string)
			} else {
				choice, _ = v["name"].(string)
			}
		}
	}
	switch choice {
	case "none":
		return nil
	case "", "auto":
		return map[string]any{"type": "auto"}
	case "required", "any":
		return map[string]any{"type": "any"}
	}
	if toWire != nil {
		choice = toWire(choice)
	}
	return map[string]any{"type": "tool", "name": choice}
}

// Betas of the request: the platform's, the subscription's, fast mode's and the server side fallback's, then those the provider adds in an
// anthropic-beta header of its own, such as one of ANTHROPIC_CUSTOM_HEADERS, which join them rather than replace them
func (c *client) betas(p *prepared) []string {
	_, drop := c.r.drop1M.Load(c.key())
	list := betas(c.route, p.where, drop)
	if p.subscription {
		list = append(list, subscriptionBetas...)
	}
	if p.fast {
		list = append(list, fastBeta)
	}
	if _, ok := p.body["fallbacks"]; ok {
		list = append(list, fallbackBeta)
	}
	for name, value := range c.route.Headers {
		if !strings.EqualFold(name, provider.Betas) {
			continue
		}
		for _, beta := range strings.Split(value, ",") {
			if beta = strings.TrimSpace(beta); beta != "" && !slices.Contains(list, beta) {
				list = append(list, beta)
			}
		}
	}
	return list
}

// Headers of the request: icebath's user agent, the route's own, the kind's for the request, the extra headers the request and the provider
// name, the betas, and the credential as the endpoint takes it. An error in words for a header the provider adds that can't be sent
func (c *client) headers(p *prepared, cfg *config.Config, settings config.View, extra map[string]string) (http.Header, error) {
	h := http.Header{}
	h.Set("User-Agent", provider.UserAgent("IcebathAgent"))
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	if p.where == direct {
		h.Set("anthropic-version", apiVersion)
	}
	key, style := strings.TrimSpace(c.route.APIKey), p.style
	if style == "kimi" || provider.BaseHostMatches(c.route.BaseURL, "opencode.ai") {
		for name, value := range provider.Attribution() {
			h.Set(name, value)
		}
	}
	for name, value := range c.route.Headers {
		h.Set(name, value)
	}
	if p.spec.RequestHeaders != nil {
		for name, value := range p.spec.RequestHeaders(p.call) {
			h.Set(name, value)
		}
	}
	if err := transport.Extra(h, cfg, p.spec, c.route, settings, p.call.Affinity, false); err != nil {
		return nil, err
	}
	for name, value := range extra {
		h.Set(name, value)
	}
	switch {
	case p.where == onBedrock:
		// Bedrock takes the betas in the body alone
		h.Del(provider.Betas)
	case len(p.betas) > 0:
		// Betas a header set above names, such as one the provider adds to a route that does not carry it, join icebath's
		list := slices.Clone(p.betas)
		for _, value := range h.Values(provider.Betas) {
			for _, beta := range strings.Split(value, ",") {
				if beta = strings.TrimSpace(beta); beta != "" && !slices.Contains(list, beta) {
					list = append(list, beta)
				}
			}
		}
		h.Set(provider.Betas, strings.Join(list, ","))
	}
	if style == "oauth" {
		h.Set("User-Agent", c.r.claude.userAgent())
		h.Set("x-app", "cli")
	}
	switch {
	case key == "" || c.route.Sign != nil:
	case p.where != direct, style == "oauth", style == "bearer":
		h.Del("X-Api-Key")
		h.Set("Authorization", "Bearer "+key)
	default:
		h.Del("Authorization")
		h.Set("X-Api-Key", key)
	}
	return h, nil
}

// authStyle returns how the route's credential is sent. Off the direct API, the platform sends it. An OAuth token is sent as a bearer
// token, or as a Claude subscription token on Anthropic's own host. A key is sent as x-api-key, as a bearer token to endpoints that
// require bearer tokens, or as a subscription token when it is a Claude sign-in token.
func authStyle(route provider.Route, where string) string {
	key := strings.TrimSpace(route.APIKey)
	switch {
	case where != direct:
		return ""
	case route.Auth == provider.AuthOAuth && nativeHost(route.BaseURL) && oauthToken(key):
		return "oauth"
	case route.Auth == provider.AuthOAuth:
		return "bearer"
	case kimiCoding(route.BaseURL):
		return "kimi"
	case bearer(normalized(route.BaseURL)):
		return "bearer"
	case thirdParty(route.BaseURL):
		return "api_key"
	case oauthToken(key):
		return "oauth"
	}
	return "api_key"
}

// OpenAI shaped messages of the request, assistant turns with what their replies carried
func (c *client) dicts(request *provider.Request) []map[string]any {
	out := make([]map[string]any, 0, len(request.Messages))
	for _, m := range request.Messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			out = append(out, map[string]any{"role": "system", "content": m.GetText()})
		case sessionsv1.Role_ROLE_USER:
			out = append(out, map[string]any{"role": "user", "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, map[string]any{"role": "tool", "tool_call_id": m.GetToolCallId(), "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_ASSISTANT:
			out = append(out, assistantDict(m, c.route.Provider))
		}
	}
	return out
}

// Text of a message, or its text and its pictures as parts, a note in place of media the API can't read
func content(text string, media []*sessionsv1.Media) any {
	if len(media) == 0 {
		return text
	}
	parts := []any{map[string]any{"type": "text", "text": text}}
	for _, item := range media {
		mime := item.GetMimeType()
		if !strings.HasPrefix(mime, "image/") {
			noun, _, _ := strings.Cut(mime, "/")
			parts = append(parts, map[string]any{"type": "text", "text": "[" + noun + " omitted: " + mime + " is not a supported " + noun + " format]"})
			continue
		}
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + mime + ";base64," +
			base64.StdEncoding.EncodeToString(item.GetData())}})
	}
	return parts
}

// conversed returns the provider a Bedrock Converse turn's record names, empty for a turn with no record.
func conversed(details []any) string {
	for _, d := range details {
		if detail, ok := d.(map[string]any); ok && detail["type"] == issuerRecord {
			return transport.Text(detail["provider"])
		}
	}
	return ""
}

// Replayed assistant turn: its text, calls and reasoning, and the blocks its reply carried when the provider given returned them, through
// this wire or through Bedrock Converse
func assistantDict(m *sessionsv1.Message, issuer string) map[string]any {
	out := map[string]any{"role": "assistant", "content": m.GetText()}
	var calls []any
	for _, call := range m.GetToolCalls() {
		calls = append(calls, map[string]any{"id": call.GetId(), "type": "function", "function": map[string]any{"name": call.GetName(),
			"arguments": call.GetArguments()}})
	}
	if len(calls) > 0 {
		out["tool_calls"] = calls
	}
	kept := transport.Carried[carried](m, carrier)
	own := kept.Issuer == issuer
	if len(kept.Details) == 0 && len(kept.Blocks) == 0 {
		converse := transport.Carried[carried](m, converseCarrier)
		kept.Details, own = converse.Details, conversed(converse.Details) == issuer
	}
	if !own {
		out["foreign_issuer"] = true
		return out
	}
	if m.GetReasoning() != "" {
		out["reasoning_content"] = m.GetReasoning()
	}
	if len(kept.Details) > 0 {
		out["reasoning_details"] = transport.DeepCopy(kept.Details)
	}
	if len(kept.Blocks) > 0 {
		out["anthropic_content_blocks"] = transport.DeepCopy(kept.Blocks)
	}
	return out
}
