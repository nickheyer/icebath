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
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// converseCarrier is the carrier name for replies that the Bedrock Converse wire stores. Turns that the same provider made through that
// wire replay from this carrier.
const converseCarrier = string(provider.ModeBedrockConverse)

// issuerRecord is the type of the turn detail that records which provider made a Bedrock Converse turn
const issuerRecord = "bedrock.native_assistant"

// carried lists the parts of a reply, beside its text and calls, that replay with the reply: its thinking blocks, and every block in its
// order when signed thinking came with a tool call
type carried struct {
	Details []any `json:"details,omitempty"`
	Blocks  []any `json:"blocks,omitempty"`
	// Provider that returned the blocks. The blocks replay only to that provider
	Issuer string `json:"issuer,omitempty"`
}

// One request shaped for the endpoint
type prepared struct {
	request *provider.Request
	route   provider.Route
	call    *provider.Call
	spec    provider.Spec
	// Kind that claims the route's address, the route's own kind when none other does
	hosted provider.Spec
	where  string
	model  string
	body   map[string]any
	header http.Header
	betas  []string
	// The request signs in with an Anthropic subscription and sends its tools under their wire names
	subscription bool
	// Tool names that the request offers. Tool calls in a subscription reply map back onto these names
	known map[string]bool
	// Tools sent under other names, by the name sent
	aliases map[string]string
	// Thinking blocks the request replays, by their fingerprints
	thinking    []string
	bedrockBase string
	tokens      int
	// Requests the provider may spread the output budget of the request's extra_body over, which a request that isn't streamed waits
	// through
	hops     int
	limits   transport.Limits
	refused  transport.Refused
	settings config.View
	// The facts known about the model, which the request replies and refusals update
	knowledge *transport.Model
	fast      bool
	// The request goes to the fast deployment for its model, the way Microsoft Foundry serves fast mode
	deployed bool
}

// kind returns the provider spec for the route: the spec from the configured provider instance with its settings resolved, otherwise the
// spec that the route plugin registers
func (c *client) kind(cfg *config.Config) provider.Spec {
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// claim returns the kind that claims the route's address, the route's own for the address its kind gives when the route names none, and
// whether one claims it
func (c *client) claim(spec provider.Spec) (provider.Spec, bool) {
	owner, claims := spec, strings.TrimSpace(c.route.BaseURL) == ""
	if claimed := c.r.models.Kind(c.route.BaseURL); claimed != "" {
		if kind, ok := c.r.providers.Spec(claimed); ok {
			owner, claims = kind, true
		}
	}
	return owner, claims
}

// hostedBy returns the kind whose facts hold for the route's address: the kind that claims it when that is another kind, else the route's
func hostedBy(spec, owner provider.Spec, claims bool) provider.Spec {
	if claims && owner.Name != spec.Name {
		return owner
	}
	return spec
}

// kinds returns the route's kind, as kind does, and the kind whose facts hold for the route's address
func (c *client) kinds(cfg *config.Config) (spec, hosted provider.Spec) {
	spec = c.kind(cfg)
	owner, claims := c.claim(spec)
	return spec, hostedBy(spec, owner, claims)
}

// prepare builds the body and headers for one request from the model knowledge: known when the request is built again after a refusal
// taught icebath something, otherwise the current knowledge from the models host
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// build builds the request as prepare does. A request sent again at standard speed passes usual, and then the fields that the provider's
// settings add ask for no tier either
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	cfg := cmp.Or(request.Config, c.r.config)
	spec := c.kind(cfg)
	// The kind that claims the address, the route's own for the address its kind gives when the route names none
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
		// Fast mode goes until the provider refused it for the model, which its refusal or its limit of 0 teaches
		p.fast = provider.TierFields(known.Facts, provider.ModeAnthropicMessages, "priority") != nil
		if !p.fast {
			delete(body, "speed")
		}
	}
	// An endpoint that refuses the field teaches the model's facts to drop it, which ApplyRefused below then does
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
		log.Warn().Msgf("Stripped %s %v from an Anthropic Messages call. The request continues without them.",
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
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Classify: request.Classify, Sent: body, Known: known}
	return p, nil
}

// outputHops returns the requests a provider may spread the max_output_tokens budget of the request's extra_body over: the fields the
// provider's settings add, with the ones the request nests in extra_body over them, at each level the deeper ones first. Never the output
// cap of the body itself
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

// deployment reports whether the request fields ask for a tier that a source lists with a separate deployment, the way Microsoft Foundry
// serves fast mode from a deployment apart from the usual model deployment.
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

// call returns what a provider hook is told of a request to the model on the route
func (c *client) call(ctx context.Context, request *provider.Request, cfg *config.Config, settings config.View, model string,
	known *transport.Model) *provider.Call {
	return &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID,
		Source: request.Source, Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(),
		UserTurn: request.UserTurn, Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
}

// extraBody returns the extra_body fields a request to the model gets before its own: the fields the kind adds for the request, then the
// provider's and its model's over them
func extraBody(spec provider.Spec, call *provider.Call, settings config.View, model string) map[string]any {
	out := map[string]any{}
	if spec.ExtraBody != nil {
		maps.Copy(out, spec.ExtraBody(call))
	}
	maps.Copy(out, transport.ExtraBody(settings, model))
	return out
}

// requestFields returns the fields of the request as one table, with the headers it adds: the fields that the provider's settings add, the
// fields that the request nests in extra_body over them, at each level the deeper ones first, and its own fields over those. Only the
// request's own extra_headers add headers, so a field of the provider's settings is a body field whatever its name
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

// headerTable returns the headers that an extra_headers field holds, by name, leaving out a header without a value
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

// overlay puts the request fields over the body: a response_format converted to the output format, and every other field unchanged but
// tool_choice, which build reads with the tools
func overlay(body map[string]any, fields map[string]any) {
	for key, value := range fields {
		switch key {
		case "response_format":
			if format, ok := value.(map[string]any); ok {
				responseFormat(body, format)
			}
		case "tool_choice":
			// build reads the tool choice before the messages, since a request without tools carries its tool history as text
		default:
			body[key] = value
		}
	}
}

// responseFormat sets the output format in the body from an OpenAI response format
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

// choice is a tool choice in the terms of the API: auto, any, none, or tool with the name of the tool it forces. Its kind is empty when the
// request asks none. serial asks for one tool call at most
type choice struct {
	kind, name string
	serial     bool
}

// choiceOf reads a tool choice in the OpenAI shape or the API's own: auto, required or any, none, a forced function or tool by its name, or
// a bare tool name. A choice in the API's shape keeps its disable_parallel_tool_use. Nothing given reads as no choice, and a choice that
// names no tool as auto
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

// wireChoice returns the tool_choice of a request that sends tools: auto when the request makes no choice, any for required, none, or the
// forced tool under the name the request sends it by, a reserved name's alias and the subscription wire name, with the choice's
// disable_parallel_tool_use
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

// takesNone reports whether the endpoint takes the API's none choice for the model: true until a refusal it taught would change or drop a
// none choice, after which a request that chooses none goes without tools
func takesNone(facts provider.Facts) bool {
	probe := facts.ApplyRefused(map[string]any{"tool_choice": map[string]any{"type": "none"}})
	kept, _ := probe["tool_choice"].(map[string]any)
	return len(kept) == 1 && kept["type"] == "none"
}

// toolless returns the messages of a request that sends no tools with their tool history as text, as upstream tool_history_for_request
// writes it, since the API refuses tool_use and tool_result blocks in a request without tools. A tool result goes as an assistant message,
// never a user one, so text a tool printed never reads as the user's. A turn with tool calls keeps its text and names the calls after it,
// without the blocks its reply kept in order, which would bring the calls back as blocks. Messages that end in tool history get an empty
// user message after it, since the API reads a request that ends in an assistant message as a reply to continue, which recent models
// refuse. Messages without tool history come back as they are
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

// textOf returns a message content as text: the text itself, or the text of each part on a line of its own, with a note for a part that
// holds no text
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

// betas returns the request betas: the platform betas, the subscription betas, the fast mode beta and the server side fallback beta, then
// the betas from an anthropic-beta header that the provider adds to the route, such as a header from ANTHROPIC_CUSTOM_HEADERS. The route
// betas join the list and do not replace it.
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

// headers builds the request headers: the icebath user agent, the headers of the kind that claims the route's address when the route is of
// another kind, the route headers, the request headers from the provider kind and from the kind claiming the address, the extra headers
// that the request and the provider set, the betas, and the credential in the form the provider's Key header setting names, a
// subscription's token as a bearer token. It returns an error that explains the problem when the provider adds a header that cannot be
// sent.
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
		// Bedrock takes the betas only in the body
		h.Del(provider.Betas)
	case len(p.betas) > 0:
		// The betas in a header set above, such as a header that the provider adds to the route, join the icebath betas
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
		// A subscription's token is a sign-in's token, never an API key, whatever form the provider's keys take
		form = provider.KeyBearer
	}
	if c.route.Sign == nil {
		form.Set(h, c.route.APIKey)
	}
	return h, nil
}

// subscription reports whether the route signs in with a subscription on the direct API: a credential its provider plugin names a sign-in's
// token, from a sign-in or given as the key, at an address whose kind speaks this API and signs its accounts in with a subscription, which
// its billing names a plan page for. Any other address takes its own keys and never a subscription token. Bedrock and Vertex sign in their
// own way
func subscription(route provider.Route, where string, owner provider.Spec) bool {
	planned := slices.ContainsFunc(owner.Billing, func(billing provider.Billing) bool { return billing.Plan != "" })
	return where == direct && owner.SignIn && planned && owner.Mode == provider.ModeAnthropicMessages &&
		(route.Auth == provider.AuthOAuth || owner.SignInKey != nil && owner.SignInKey(strings.TrimSpace(route.APIKey)))
}

// history returns the request messages in the OpenAI shape the conversion reads, each with the index of the request message it came from
// (-1 for one the wire adds), and the tools the request offers. The tools go unless the model takes none, or the request chooses none where
// the endpoint refused the API's none choice, which then keeps the model from tools the way upstream does: no tools at all. A request
// without tools carries its tool history as text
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

// echoes reports whether every replayed assistant turn carries its reasoning, which the conversion sends as a thinking block: the route's
// kind or the kind claiming its address states the provider refuses a turn without it, or a refusal of a turn without it taught so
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

// dicts converts the request messages to OpenAI shaped messages, and gives assistant turns the extra content that their replies carried.
// Each comes with the index of the request message it converts. echo gives every assistant turn its reasoning as assistantDict says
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

// content returns the message text, or the text and the pictures as parts, with a note in place of media that the API cannot read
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

// conversed returns the provider that a Bedrock Converse turn records in its issuer record, or an empty string when the turn has no issuer
// record.
func conversed(details []any) string {
	for _, d := range details {
		if detail, ok := d.(map[string]any); ok && detail["type"] == issuerRecord {
			return transport.Text(detail["provider"])
		}
	}
	return ""
}

// assistantDict builds a replayed assistant turn: its text and calls, then its reasoning and the blocks its reply carried when issuer
// returned them, through this wire or through Bedrock Converse. A turn from another issuer gets the foreign_issuer flag instead of the
// reasoning and blocks. With echo every turn carries its readable reasoning, a single space for a turn with none, and never another
// issuer's blocks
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
