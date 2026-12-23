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

	"github.com/lotekrelay/icebath/v2/internal/config"
	anthropicconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/anthropicmessages/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// converseCarrier identifies stored replies produced by the Bedrock Converse transport.
const converseCarrier = string(provider.ModeBedrockConverse)

// issuerRecord marks the detail entry recording which provider created a Bedrock Converse turn.
const issuerRecord = "bedrock.native_assistant"

// carried stores thinking blocks and ordered content blocks alongside the issuing provider.
type carried struct {
	Details []any `json:"details,omitempty"`
	Blocks  []any `json:"blocks,omitempty"`
	// Provider that returned the blocks; blocks replay only to that provider.
	Issuer string `json:"issuer,omitempty"`
}

// prepared stores a built Anthropic Messages request and its runtime metadata.
type prepared struct {
	request *provider.Request
	route   provider.Route
	call    *provider.Call
	spec    provider.Spec
	// Spec of the host claiming the route's BaseURL, or the route's own spec.
	hosted provider.Spec
	where  string
	model  string
	body   map[string]any
	header http.Header
	betas  []string
	// True when authenticating with a Claude subscription.
	subscription bool
	// Offered tool names for mapping subscription wire names back.
	known map[string]bool
	// Reserved tool aliases keyed by sent name.
	aliases map[string]string
	// Fingerprints of replayed signed thinking blocks.
	thinking    []string
	bedrockBase string
	tokens      int
	// Expected request hops for output-budget scaling on non-streaming calls.
	hops     int
	limits   transport.Limits
	refused  transport.Refused
	settings config.View
	// Learned model capabilities and limits.
	knowledge *transport.Model
	fast      bool
	// True when targeting a separate fast-mode deployment (for example, Microsoft Foundry).
	deployed bool
}

// kind returns the resolved provider spec for the route.
func (c *client) kind(cfg *config.Config) provider.Spec {
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// claim returns the provider spec claiming the route's BaseURL and whether one was found. A kind other than the route's own is resolved
// for the route's BaseURL, so what it declares, such as the Messages platform, is what it declares for that address.
func (c *client) claim(spec provider.Spec) (provider.Spec, bool) {
	owner, claims := spec, strings.TrimSpace(c.route.BaseURL) == ""
	if claimed := c.r.models.Kind(c.route.BaseURL); claimed != "" {
		if kind, ok := c.r.providers.Spec(claimed); ok {
			if kind.Name != spec.Name && kind.Resolve != nil {
				kind.BaseURL = c.route.BaseURL
				kind = kind.Resolve(kind, config.View{})
			}
			owner, claims = kind, true
		}
	}
	return owner, claims
}

// hostedBy returns owner when a distinct provider claims the address, or spec otherwise.
func hostedBy(spec, owner provider.Spec, claims bool) provider.Spec {
	if claims && owner.Name != spec.Name {
		return owner
	}
	return spec
}

// kinds returns the route spec and the effective host spec.
func (c *client) kinds(cfg *config.Config) (spec, hosted provider.Spec) {
	spec = c.kind(cfg)
	owner, claims := c.claim(spec)
	return spec, hostedBy(spec, owner, claims)
}

// prepare builds a request using known model facts (or fetches them if known is nil).
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// build constructs the Anthropic Messages request body and headers, stripping service tiers when usual is true.
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	cfg := cmp.Or(request.Config, c.r.config)
	spec := c.kind(cfg)
	owner, claims := c.claim(spec)
	hosted := hostedBy(spec, owner, claims)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	model := cmp.Or(strings.TrimSpace(request.Model), c.route.Model)
	where := platform(c.route, spec, hosted)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, model)
	}
	call := c.call(ctx, request, cfg, settings, model, known)
	provided := extraBody(spec, call, settings, model)
	if usual {
		provided = known.Facts.WithoutTier(provided)
	}
	fields, headers := requestFields(provided, request.Extra)
	p := &prepared{request: request, route: c.route, spec: spec, hosted: hosted, where: where, settings: settings, known: map[string]bool{},
		bedrockBase: cfg.GetString(anthropicconfig.BedrockBaseURL), knowledge: known, hops: outputHops(provided, request.Extra), call: call}
	p.subscription = claims && subscription(c.route, where, owner)

	for _, tool := range request.Tools {
		if function, ok := tool["function"].(map[string]any); ok {
			if name, _ := function["name"].(string); name != "" {
				p.known[name] = true
			}
		}
	}
	chosen := choiceOf(fields["tool_choice"])
	dicts, _, offered := c.history(request, chosen, known.Facts)
	caching := c.r.registry.Caching(cfg, request, c.route, known.Facts)
	known.Marked = caching.On
	messages, tools := caching.Plan(dicts, offered)
	tools, p.aliases = transport.Reserved(tools, spec.ReservedTools)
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
		body["tool_choice"] = wireChoice(chosen, p.aliases, toWire)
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
	overlay(body, fields)
	p.deployed = deployment(known.Facts, fields)
	if speed, _ := body["speed"].(string); speed == "fast" {
		// Enable fast mode only when the model facts allow priority tier fields.
		p.fast = provider.TierFields(known.Facts, provider.ModeAnthropicMessages, "priority") != nil
		if !p.fast {
			delete(body, "speed")
		}
	}
	// Server-side fallbacks are omitted automatically once learned as refused.
	if where == direct && !p.subscription && cfg.GetBool(anthropicconfig.Fallbacks) {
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
		log.Warn().Msgf("Stripped %s %v from Anthropic Messages request.",
			strs.Count(len(leaked), "Responses-only field"), leaked)
	}
	body = known.Facts.ApplyRefused(body)
	p.body = body
	p.tokens = known.Tokens(body)
	p.betas = c.betas(p)
	header, err := c.headers(p, cfg, settings, headers)
	if err != nil {
		return nil, err
	}
	p.header = header
	p.limits = transport.Limits{Config: cfg, Settings: settings, Model: model, Local: c.route.Local, Tokens: p.tokens, Deadline: request.Deadline,
		Floor: known.Floor()}
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Kinds: c.r.providers, Classify: request.Classify, Sent: body,
		Known: known}
	return p, nil
}

// outputHops merges extra_body layers from provider settings and the request to compute output budget hops.
func outputHops(provided, extra map[string]any) int {
	table := maps.Clone(provided)
	if table == nil {
		table = map[string]any{}
	}
	var put func(layer map[string]any)
	put = func(layer map[string]any) {
		if nested, ok := layer["extra_body"].(map[string]any); ok {
			put(nested)
		}
		for key, value := range layer {
			if key != "extra_body" {
				table[key] = value
			}
		}
	}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		put(nested)
	}
	return transport.OutputHops(table)
}

// deployment reports whether extra selects a tier-specific model deployment.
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

// call builds the provider.Call metadata passed to provider hooks.
func (c *client) call(ctx context.Context, request *provider.Request, cfg *config.Config, settings config.View, model string,
	known *transport.Model) *provider.Call {
	return &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID,
		Source: request.Source, Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(),
		UserTurn: request.UserTurn, Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
}

// extraBody merges spec-level and provider/model-level extra_body fields.
func extraBody(spec provider.Spec, call *provider.Call, settings config.View, model string) map[string]any {
	out := map[string]any{}
	if spec.ExtraBody != nil {
		maps.Copy(out, spec.ExtraBody(call))
	}
	maps.Copy(out, transport.ExtraBody(settings, model))
	return out
}

// requestFields flattens extra_body layers over provided and extracts request-level extra_headers.
func requestFields(provided, extra map[string]any) (map[string]any, map[string]string) {
	fields, headers := maps.Clone(provided), map[string]string{}
	if fields == nil {
		fields = map[string]any{}
	}
	var put func(layer map[string]any)
	put = func(layer map[string]any) {
		if nested, ok := layer["extra_body"].(map[string]any); ok {
			put(nested)
		}
		for key, value := range layer {
			switch key {
			case "extra_body":
			case "extra_headers":
				maps.Copy(headers, headerTable(value))
			default:
				fields[key] = value
			}
		}
	}
	put(extra)
	return fields, headers
}

// headerTable converts an extra_headers map to string key-value pairs.
func headerTable(value any) map[string]string {
	out := map[string]string{}
	switch table := value.(type) {
	case map[string]string:
		maps.Copy(out, table)
	case map[string]any:
		for name, v := range table {
			if v != nil {
				out[name] = fmt.Sprint(v)
			}
		}
	}
	return out
}

// overlay applies request fields onto body, converting response_format and skipping tool_choice (handled earlier).
func overlay(body map[string]any, fields map[string]any) {
	for key, value := range fields {
		switch key {
		case "response_format":
			if format, ok := value.(map[string]any); ok {
				responseFormat(body, format)
			}
		case "tool_choice":
			// tool_choice is processed before messages because toolless requests serialize tool history as text.
		default:
			body[key] = value
		}
	}
}

// responseFormat translates an OpenAI response_format object into Anthropic output_config.format.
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

// choice represents an Anthropic tool_choice setting.
type choice struct {
	kind, name string
	serial     bool
}

// choiceOf parses an OpenAI or Anthropic tool_choice value into a normalized choice.
func choiceOf(value any) choice {
	text := ""
	switch v := value.(type) {
	case nil:
		return choice{}
	case string:
		text = strings.TrimSpace(v)
	case map[string]any:
		serial, _ := v["disable_parallel_tool_use"].(bool)
		switch kind, _ := v["type"].(string); kind {
		case "auto", "required", "none", "any":
			chosen := choiceOf(kind)
			chosen.serial = serial && chosen.kind != "none"
			return chosen
		default:
			function, _ := v["function"].(map[string]any)
			name := cmp.Or(transport.Text(function["name"]), transport.Text(v["name"]))
			if name == "" {
				return choice{kind: "auto", serial: serial}
			}
			return choice{kind: "tool", name: name, serial: serial}
		}
	}
	switch text {
	case "", "auto":
		return choice{kind: "auto"}
	case "required", "any":
		return choice{kind: "any"}
	case "none":
		return choice{kind: "none"}
	}
	return choice{kind: "tool", name: text}
}

// wireChoice builds the Anthropic tool_choice payload, applying reserved aliases and subscription wire names.
func wireChoice(chosen choice, aliases map[string]string, toWire func(string) string) map[string]any {
	out := map[string]any{"type": cmp.Or(chosen.kind, "auto")}
	if chosen.kind == "tool" {
		name := chosen.name
		for alias, original := range aliases {
			if original == name {
				name = alias
				break
			}
		}
		if toWire != nil {
			name = toWire(name)
		}
		out["name"] = name
	}
	if chosen.serial {
		out["disable_parallel_tool_use"] = true
	}
	return out
}

// takesNone reports whether the model accepts tool_choice.type="none".
func takesNone(facts provider.Facts) bool {
	probe := facts.ApplyRefused(map[string]any{"tool_choice": map[string]any{"type": "none"}})
	kept, _ := probe["tool_choice"].(map[string]any)
	return len(kept) == 1 && kept["type"] == "none"
}

// toolless converts tool calls and results to assistant text blocks when no tools are sent, appending an empty user turn if needed.
func toolless(messages []map[string]any) []map[string]any {
	history := func(m map[string]any) bool { return m["role"] == "tool" || m["tool_calls"] != nil }
	if !slices.ContainsFunc(messages, history) {
		return messages
	}
	out := make([]map[string]any, 0, len(messages)+1)
	for _, m := range messages {
		calls, _ := m["tool_calls"].([]any)
		switch {
		case m["role"] == "tool":
			out = append(out, map[string]any{"role": "assistant", "content": "[Tool result " + transport.Text(m["tool_call_id"]) + "]: " +
				textOf(m["content"])})
		case m["role"] == "assistant" && len(calls) > 0:
			lines := make([]string, 0, len(calls))
			for _, c := range calls {
				call, _ := c.(map[string]any)
				function, _ := call["function"].(map[string]any)
				lines = append(lines, "  "+cmp.Or(transport.Text(function["name"]), "tool")+"("+transport.Text(function["arguments"])+")")
			}
			text := textOf(m["content"])
			if text != "" {
				text += "\n"
			}
			rewritten := maps.Clone(m)
			delete(rewritten, "tool_calls")
			delete(rewritten, "anthropic_content_blocks")
			rewritten["content"] = text + "[Tool calls:\n" + strings.Join(lines, "\n") + "\n]"
			out = append(out, rewritten)
		default:
			out = append(out, m)
		}
	}
	if history(messages[len(messages)-1]) {
		out = append(out, map[string]any{"role": "user", "content": ""})
	}
	return out
}

// textOf flattens message content into plain text, noting non-text parts.
func textOf(content any) string {
	switch c := content.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		lines := make([]string, 0, len(c))
		for _, p := range c {
			switch part := p.(type) {
			case string:
				lines = append(lines, part)
			case map[string]any:
				if kind := part["type"]; kind == nil || kind == "text" {
					lines = append(lines, transport.Text(part["text"]))
					continue
				}
				lines = append(lines, "[non-text content]")
			default:
				lines = append(lines, "[non-text content]")
			}
		}
		return strings.Join(lines, "\n")
	}
	return fmt.Sprint(content)
}

// betas combines platform, subscription, fast-mode, fallback, and route-level anthropic-beta flags.
func (c *client) betas(p *prepared) []string {
	_, drop := c.r.drop1M.Load(c.key())
	list := betas(p.where, p.spec, p.hosted, drop)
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

// headers assembles the HTTP headers for the request, merging host, route, provider, and auth headers.
func (c *client) headers(p *prepared, cfg *config.Config, settings config.View, extra map[string]string) (http.Header, error) {
	h := http.Header{}
	h.Set("User-Agent", provider.UserAgent("IcebathAgent"))
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	if p.where == direct {
		h.Set("anthropic-version", apiVersion)
	}
	claimed := p.hosted.Name != p.spec.Name
	if claimed {
		for name, value := range p.hosted.Headers {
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
	if claimed && p.hosted.RequestHeaders != nil {
		for name, value := range p.hosted.RequestHeaders(p.call) {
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
		// Bedrock expects betas in the request body rather than headers.
		h.Del(provider.Betas)
	case len(p.betas) > 0:
		// Merge any anthropic-beta header values with the computed beta list.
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
	form := c.route.KeyForm()
	if p.subscription {
		h.Set("User-Agent", c.r.claude.userAgent())
		h.Set("x-app", "cli")
		// Subscription credentials always use Bearer authentication.
		form = provider.KeyBearer
	}
	if c.route.Sign == nil {
		form.Set(h, c.route.APIKey)
	}
	return h, nil
}

// subscription reports whether the request uses a Claude subscription token on the direct API.
func subscription(route provider.Route, where string, owner provider.Spec) bool {
	planned := slices.ContainsFunc(owner.Billing, func(billing provider.Billing) bool { return billing.Plan != "" })
	return where == direct && owner.SignIn && planned && owner.Mode == provider.ModeAnthropicMessages &&
		(route.Auth == provider.AuthOAuth || owner.SignInKey != nil && owner.SignInKey(strings.TrimSpace(route.APIKey)))
}

// history builds the intermediate message list and effective tool list, converting tool history to text if no tools are sent.
func (c *client) history(request *provider.Request, chosen choice, facts provider.Facts) ([]map[string]any, []int, []map[string]any) {
	offered := request.Tools
	if facts.Tools == provider.No || chosen.kind == "none" && !takesNone(facts) {
		offered = nil
	}
	dicts, rows := c.dicts(request, c.echoes(request, facts))
	if len(offered) == 0 {
		dicts = toolless(dicts)
		for len(rows) < len(dicts) {
			rows = append(rows, -1)
		}
	}
	return dicts, rows, offered
}

// echoes reports whether replayed assistant turns must include reasoning content.
func (c *client) echoes(request *provider.Request, facts provider.Facts) bool {
	cfg := cmp.Or(request.Config, c.r.config)
	spec, hosted := c.kinds(cfg)
	if spec.EchoesReasoning || hosted.EchoesReasoning || cfg.GetBool(transportconfig.ReasoningEcho) {
		return true
	}
	for _, field := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
		if remedy, ok := facts.Remedy(transport.EchoField(field)); ok && remedy.Kind == provider.RemedyOn {
			return true
		}
	}
	return false
}

// dicts converts request messages to intermediate maps and records their original indices.
func (c *client) dicts(request *provider.Request, echo bool) ([]map[string]any, []int) {
	out := make([]map[string]any, 0, len(request.Messages))
	rows := make([]int, 0, len(request.Messages))
	for i, m := range request.Messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_SYSTEM:
			out = append(out, map[string]any{"role": "system", "content": m.GetText()})
		case sessionsv1.Role_ROLE_USER:
			out = append(out, map[string]any{"role": "user", "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_TOOL:
			out = append(out, map[string]any{"role": "tool", "tool_call_id": m.GetToolCallId(), "content": content(m.GetText(), m.GetMedia())})
		case sessionsv1.Role_ROLE_ASSISTANT:
			out = append(out, assistantDict(m, c.route.Provider, echo))
		default:
			continue
		}
		rows = append(rows, i)
	}
	return out, rows
}

// content returns text directly or builds multimodal parts with notes for unsupported media types.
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

// conversed returns the provider ID recorded in a Bedrock Converse issuer detail entry.
func conversed(details []any) string {
	for _, d := range details {
		if detail, ok := d.(map[string]any); ok && detail["type"] == issuerRecord {
			return transport.Text(detail["provider"])
		}
	}
	return ""
}

// assistantDict converts an assistant message, preserving reasoning and ordered blocks only when issued by the same provider.
func assistantDict(m *sessionsv1.Message, issuer string, echo bool) map[string]any {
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
	if echo {
		out["reasoning_content"] = cmp.Or(m.GetReasoning(), " ")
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
