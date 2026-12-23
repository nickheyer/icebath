package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	codexconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexresponses/config"
	promptconfig "github.com/lotekrelay/icebath/v2/internal/prompt/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// xaiWebSearch is the web_search tool name on xAI when the user's own search backend runs the search, because xAI reserves the name
// web_search for its built-in search
const xaiWebSearch = "icebath_web_search"

// prepared stores a built Responses API request and its metadata.
type prepared struct {
	request *provider.Request
	route   provider.Route
	call    *provider.Call
	spec    provider.Spec
	// Spec claiming the route's base URL, or the route's own spec if unclaimed.
	hosted   provider.Spec
	settings config.View
	cfg      *config.Config
	// Endpoint type flags.
	codex, xai bool
	// Request model ID and encrypted-reasoning issuer key.
	model, issuer string
	body          map[string]any
	header        http.Header
	url           string
	aliases       map[string]string
	// Parameter names for tools declared as Responses custom text tools, keyed by original tool name.
	customParams map[string]string
	tokens       int
	limits       transport.Limits
	refused      transport.Refused
	// Model facts updated from responses and errors.
	knowledge *transport.Model
	// Request asks for all-turns reasoning, which a model may reject.
	allTurns bool
	// True for OpenAI's official Codex backend, where identity headers take precedence.
	official bool
	// True when a provider kind declares that the route's address takes only Chat Completions requests.
	chatOnly bool
	// Send zstd-compressed request body.
	compress bool
	// Request asks for the flex service tier.
	flex bool
	// Encrypted reasoning and compaction blob digests replayed in this request.
	replayed map[string]bool
	// Encrypted blob digests omitted because they were refused.
	withheld map[string]bool
	// Recover leaked tool-call text as an incomplete turn (agent turns only).
	recovering bool
	// Extra-body hop multiplier applied to the call silence timeout.
	hops int
}

// kind returns the resolved provider spec for the route.
func (c *client) kind(cfg *config.Config) provider.Spec {
	if c.route.Resolved != nil {
		return *c.route.Resolved
	}
	if instance, ok := c.r.providers.Instance(cfg, c.route.Provider); ok && instance.ID == c.route.Provider && instance.Spec.Name == c.route.Spec {
		return instance.Spec
	}
	spec, _ := c.r.providers.RouteSpec(c.route)
	return spec
}

// kinds returns the route's spec and the spec claiming its base URL (or the route's spec if unclaimed).
func (c *client) kinds(cfg *config.Config) (spec, hosted provider.Spec) {
	spec = c.kind(cfg)
	hosted = spec
	if claimed := c.r.models.Kind(c.route.BaseURL); claimed != "" && claimed != spec.Name {
		hosted, _ = c.r.providers.Spec(claimed)
	}
	return spec, hosted
}

// fieldTurns is the field that asks for every turn's reasoning. When the provider refuses it, later requests for the model leave it out.
const fieldTurns = "reasoning.context"

// fieldCustomTools tracks whether the endpoint accepts Responses custom text tools, both declared and replayed as custom_tool_call items.
const fieldCustomTools = "tools.custom"

// backend reports whether the route targets ChatGPT's Codex backend.
func (c *client) backend(spec, hosted provider.Spec) bool {
	return issued(spec, hosted) || c.claim().SignIn
}

// issued reports whether either spec marks encrypted items as issued by ChatGPT's Codex backend.
func issued(spec, hosted provider.Spec) bool {
	return hosted.ResponsesIssuer == "codex_backend" || spec.ResponsesIssuer == "codex_backend"
}

// claim returns what the registered provider kinds declare about the route's address.
func (c *client) claim() provider.Claim {
	if c.r.providers == nil {
		return provider.Claim{Mode: provider.ModeChatCompletions}
	}
	return c.r.providers.Claim(c.route.BaseURL)
}

// shape initializes a prepared request with its specs, settings, model facts, and call context.
func (c *client) shape(ctx context.Context, request *provider.Request, known *transport.Model) *prepared {
	cfg := cmp.Or(request.Config, c.r.config)
	spec, hosted := c.kinds(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	p := &prepared{request: request, route: c.route, spec: spec, hosted: hosted, settings: settings, cfg: cfg}
	claim := c.claim()
	p.official, p.chatOnly = claim.SignIn, claim.Claimed && claim.Mode == provider.ModeChatCompletions
	p.codex = p.official || issued(spec, hosted)
	p.xai = hosted.ResponsesIssuer == "xai_responses" || spec.ResponsesIssuer == "xai_responses"
	p.issuer = issuerOf(p)
	model := cmp.Or(request.Model, c.route.Model)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, model)
	}
	p.knowledge = known
	p.model = model
	if override, _ := request.Extra["model"].(string); override != "" {
		p.model = override
	}
	p.call = &provider.Call{Context: ctx, Route: c.route, Model: model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Ask: request.Reasoning.Ask(), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
	return p
}

// unsaid returns the instructions for a request that brings none, since the API requires some: icebath's persona, or a line that names
// nothing for a route whose provider goes without icebath's identity.
func unsaid(cfg *config.Config, route provider.Route) string {
	if slices.Contains(provider.PromptParts(cfg, route), promptconfig.Identity) {
		return provider.Persona
	}
	return provider.Plain
}

// prepare builds a Responses API request using known model facts (or refreshed facts if known is nil).
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	p := c.shape(ctx, request, known)
	cfg, spec, hosted, settings, model := p.cfg, p.spec, p.hosted, p.settings, p.call.Model
	known = p.knowledge
	if p.chatOnly {
		return nil, fmt.Errorf("%s only accepts Chat Completions requests. Set its request format to chat completions in /providers.", cmp.Or(spec.Label(), c.route.Provider))
	}

	instructions, payload := "", request.Messages
	if len(payload) > 0 && payload[0].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
		instructions, payload = strings.TrimSpace(payload[0].GetText()), payload[1:]
	}
	instructions = cmp.Or(instructions, unsaid(cfg, c.route))
	sanitize := func(s string) string { return s }
	if p.codex {
		sanitize = neutralize
	}
	// Enable native compaction only when the model supports it and the endpoint allows it.
	_, compaction := request.Extra["context_management"]
	compaction = compaction && !hosted.ResponsesNoNativeCompaction && known.Facts.Compacts == provider.Yes
	verdicts := replayKey(request.SessionID, p.issuer, p.model)
	encrypted := !c.r.off(verdicts) && !((spec.ResponsesToolReasoningOff || hosted.ResponsesToolReasoningOff) && afterTools(payload))
	p.replayed, p.withheld = map[string]bool{}, map[string]bool{}
	newest := encrypted && (spec.ResponsesNewestReasoning || hosted.ResponsesNewestReasoning)
	rules := replayRules{issuer: p.issuer, model: p.model, account: accountOf(c.route), encrypted: encrypted, ids: !hosted.ResponsesDropReplayItemIDs, compaction: compaction,
		typed: p.issuer == "codex_backend", noCustom: !allowsCustom(p), sanitize: sanitize, newestOnly: newest, replayed: p.replayed, withheld: p.withheld,
		refused: func(digest string) bool { return c.r.refusedBlob(verdicts, digest) }, warned: &c.r.crossWarned, raster: c.r.raster}
	items, sources, err := input(ctx, payload, rules)
	if errors.Is(err, errVideo) {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: p.model, Kind: provider.ErrInvalidRequest, Own: true, Err: err,
			Message: fmt.Sprintf("%s does not support video in messages. Choose a model that supports video or remove the video.", p.model)}
	}
	if err != nil {
		return nil, err
	}
	if compaction {
		items = pruneCheckpointed(items, sources, known.Image)
	}
	tools, aliases, err := c.tools(p, request.Tools)
	if err != nil {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: p.model, Kind: provider.ErrInvalidRequest, Own: true, Err: err,
			Message: err.Error()}
	}
	if known.Facts.Tools == provider.No {
		tools = nil
	}
	p.aliases = aliases
	body := map[string]any{"model": p.model, "instructions": sanitize(instructions), "input": items, "store": false}
	if len(tools) > 0 {
		body["tools"], body["tool_choice"], body["parallel_tool_calls"] = tools, "auto", true
	}
	scope := p.call.Scope
	key := cmp.Or(transport.CacheKey(instructions, tools, scope), scope)
	// Endpoints that pin prompt caches via a server slot header take the cache key in that header instead of prompt_cache_key.
	slot := cmp.Or(spec.CacheSlot, hosted.CacheSlot, c.r.registry.SlotKeyed(c.route, known.Facts))
	if !hosted.ResponsesOmitPromptCacheKey && slot == "" && key != "" {
		body["prompt_cache_key"] = key
	}
	if retention := c.cacheRetention(cfg, request, spec, hosted); retention != "" {
		body["prompt_cache_retention"] = retention
	}
	effort, enabled := c.reasoning(p, model)
	p.allTurns = enabled && !p.codex && (spec.ResponsesAllTurns || hosted.ResponsesAllTurns) && known.Facts.Sends(fieldTurns)
	maps.Copy(body, c.reasoningFields(p, effort, enabled, encrypted))
	// Omit text verbosity when model facts mark it unsupported.
	takes, stated := known.Facts.Extra["support_verbosity"].(bool)
	if verbosity := cfg.GetString(codexconfig.TextVerbosity); verbosity != "" && !p.xai && (takes || !stated) {
		body["text"] = map[string]any{"verbosity": verbosity}
	}
	if temperature := spec.Temperature(known.Facts, request.Temperature); temperature != nil {
		body["temperature"] = *temperature
	}
	if format := request.Format; format != nil {
		text, _ := body["text"].(map[string]any)
		if text == nil {
			text = map[string]any{}
		}
		text["format"] = map[string]any{"type": "json_schema", "name": format.Name, "schema": format.Schema, "strict": format.Strict}
		body["text"] = text
	}
	// Set max_output_tokens only for non-Codex endpoints because the Codex backend rejects it.
	if !p.codex {
		limit := request.MaxTokens
		if spec.OutputCap != nil {
			limit = spec.OutputCap(p.call, limit)
		} else if limit <= 0 {
			limit = spec.DefaultMaxTokens
		}
		if limit > 0 {
			body["max_output_tokens"] = known.OutputCap(limit, 0)
		}
	}
	// Layer spec, provider/model extra_body, and per-request extra fields.
	provided := map[string]any{}
	if spec.ExtraBody != nil {
		maps.Copy(provided, spec.ExtraBody(p.call))
	}
	maps.Copy(provided, transport.ExtraBody(settings, model))
	extra := maps.Clone(provided)
	if nested, ok := request.Extra["extra_body"].(map[string]any); ok {
		maps.Copy(extra, nested)
	}
	p.hops = transport.OutputHops(extra)
	maps.Copy(body, provided)
	headers := map[string]string{}
	addHeaders := func(raw any) {
		switch table := raw.(type) {
		case map[string]string:
			for name, value := range table {
				headers[name] = value
			}
		case map[string]any:
			for name, value := range table {
				if value != nil {
					headers[name] = fmt.Sprint(value)
				}
			}
		}
	}
	addHeaders(body["extra_headers"])
	for k, v := range request.Extra {
		switch k {
		case "extra_body":
			if nested, ok := v.(map[string]any); ok {
				addHeaders(nested["extra_headers"])
				maps.Copy(body, nested)
			}
		case "extra_headers":
			addHeaders(v)
		case "context_management":
			if compaction {
				body[k] = v
			}
		default:
			body[k] = v
		}
	}
	delete(body, "extra_headers")
	body["model"] = p.model
	if given, ok := body["instructions"].(string); ok {
		body["instructions"] = sanitize(given)
	}
	// Move system instructions into a leading developer message when top-level instructions are uncached.
	if known.Facts.DeveloperInstructions == provider.Yes && !p.xai {
		_, kept := request.Extra["instructions"]
		developer(body, sanitize(instructions), kept)
	}
	if _, ok := body["prompt_cache_options"]; ok {
		delete(body, "prompt_cache_options")
		log.Warn().Msg("Dropped prompt_cache_options: not a Responses field (use extra_body for wire-only fields).")
	}
	if key, ok := body["prompt_cache_key"].(string); ok {
		if bounded := transport.BoundedKey(key); bounded != "" {
			body["prompt_cache_key"] = bounded
		} else {
			delete(body, "prompt_cache_key")
		}
	}
	if tier := known.Facts.AskedTier(body); tier != "" && known.Facts.TierRefused(provider.ModeCodexResponses, tier) {
		body = known.Facts.WithoutTier(body)
	}
	p.flex = body["service_tier"] == "flex"
	if p.codex {
		// The Codex backend scopes prompt caching by session_id, so sibling subagents share their scope.
		session := request.SessionID
		if transport.IsSibling(scope) {
			session = scope
		}
		if session != "" {
			headers["session_id"] = session
		}
		if key, _ := body["prompt_cache_key"].(string); key != "" {
			headers["x-client-request-id"] = key
		} else if bounded := transport.BoundedKey(scope); bounded != "" {
			headers["x-client-request-id"] = bounded
		}
		if _, ok := body["prompt_cache_retention"]; ok {
			delete(body, "prompt_cache_retention")
			log.Warn().Msgf("Dropped unsupported prompt_cache_retention at consumer Codex wire boundary (model=%s).", p.model)
		}
	}
	if slot != "" && request.SessionID != "" {
		headers[slot] = scope
		if _, ok := body["prompt_cache_key"]; !ok {
			if bounded := transport.BoundedKey(key); bounded != "" {
				body["prompt_cache_key"] = bounded
			}
		}
	}
	if spec.Finish != nil {
		spec.Finish(p.call, body)
	}
	body = known.Facts.ApplyRefused(body)
	p.body = body
	p.tokens = known.Tokens(body) + p.replayedTokens(request.Messages)
	address, err := transport.Endpoint(c.route.BaseURL, "/responses")
	if err != nil {
		return nil, err
	}
	p.url = address
	p.compress = p.official && cfg.GetBool(codexconfig.Compress)
	p.recovering = hooks.TurnOf(ctx).Helper == ""
	header, err := c.headers(p, headers)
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

// headers constructs HTTP headers for the request, re-applying official Codex identity headers last so they take precedence.
func (c *client) headers(p *prepared, extra map[string]string) (http.Header, error) {
	h := http.Header{}
	agent := "IcebathAgent"
	if p.xai {
		agent = "Icebath-Agent"
	}
	h.Set("User-Agent", provider.UserAgent(agent))
	kinds := []provider.Spec{p.spec}
	if p.hosted.Name != p.spec.Name {
		kinds = append(kinds, p.hosted)
	}
	own := func() {
		for _, kind := range kinds {
			if kind.RequestHeaders != nil {
				for name, value := range kind.RequestHeaders(p.call) {
					h.Set(name, value)
				}
			}
		}
	}
	for name, value := range c.route.Headers {
		h.Set(name, value)
	}
	own()
	for name, value := range extra {
		h.Set(name, value)
	}
	if err := transport.Extra(h, p.cfg, p.spec, c.route, p.settings, p.call.Affinity, true); err != nil {
		return nil, err
	}
	if c.route.Sign == nil {
		c.route.KeyForm().Set(h, c.route.APIKey)
	}
	if p.official {
		own()
	}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream")
	return h, nil
}

// singleRequired reports whether raw is a single-element required list naming param.
func singleRequired(raw any, param string) bool {
	switch list := raw.(type) {
	case []string:
		return len(list) == 1 && list[0] == param
	case []any:
		if len(list) != 1 {
			return false
		}
		name, _ := list[0].(string)
		return name == param
	}
	return false
}

// freeformParam returns the single required unconstrained string parameter name and description when function takes freeform text.
func freeformParam(function map[string]any) (string, string, bool) {
	if strict, _ := function["strict"].(bool); strict {
		return "", "", false
	}
	params, ok := function["parameters"].(map[string]any)
	if !ok || params["type"] != "object" {
		return "", "", false
	}
	props, ok := params["properties"].(map[string]any)
	if !ok || len(props) != 1 {
		return "", "", false
	}
	for param, raw := range props {
		if strings.TrimSpace(param) == "" || !singleRequired(params["required"], param) {
			return "", "", false
		}
		prop, ok := raw.(map[string]any)
		if !ok || prop["type"] != "string" {
			return "", "", false
		}
		for _, constraint := range []string{"enum", "const", "pattern", "format", "minLength", "maxLength", "oneOf", "anyOf", "allOf"} {
			if _, constrained := prop[constraint]; constrained {
				return "", "", false
			}
		}
		desc, _ := prop["description"].(string)
		return param, strings.TrimSpace(desc), true
	}
	return "", "", false
}

// allowsCustom reports whether a request declares single-string tools as Responses custom text tools and replays their calls as
// custom_tool_call items: on every endpoint except xAI's, until the model refuses custom tools.
func allowsCustom(p *prepared) bool {
	return !p.xai && (p.knowledge == nil || p.knowledge.Facts.Sends(fieldCustomTools))
}

// tools converts request tools to Responses format, handling custom freeform text tools, built-in web_search, reserved tool renames, and Codex Harmony token sanitization.
func (c *client) tools(p *prepared, defs []map[string]any) ([]map[string]any, map[string]string, error) {
	allowCustom := allowsCustom(p)
	customParams := map[string]string{}
	var tools []map[string]any
	for _, def := range defs {
		function, _ := def["function"].(map[string]any)
		name, _ := function["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		description, _ := function["description"].(string)
		if allowCustom {
			if param, paramDesc, ok := freeformParam(function); ok {
				if paramDesc != "" && !strings.Contains(description, paramDesc) {
					if strings.TrimSpace(description) != "" {
						description += "\n\n" + paramDesc
					} else {
						description = paramDesc
					}
				}
				customParams[name] = param
				tools = append(tools, map[string]any{"type": "custom", "name": name, "description": description, "format": map[string]any{"type": "text"}})
				continue
			}
		}
		strict, _ := function["strict"].(bool)
		parameters, has := function["parameters"]
		if !has {
			parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		// xAI's Responses API fails to compile a grammar from patterns, formats or enums with a slash in a value, so icebath drops those
		// keywords from the schema before it reaches xAI
		if object, ok := parameters.(map[string]any); ok && p.xai {
			object, _ = schema.Plain(object)
			parameters, _ = schema.Slashless(object)
		}
		tools = append(tools, map[string]any{"type": "function", "name": name, "description": description, "strict": strict, "parameters": parameters})
	}
	aliases := map[string]string{}
	at := slices.IndexFunc(tools, func(tool map[string]any) bool { return tool["name"] == "web_search" })
	backend := strings.ToLower(strings.TrimSpace(p.request.WebSearch))
	switch {
	case at < 0:
	case p.xai && (backend == "" || backend == "xai"), p.codex && backend == "openai-native":
		delete(customParams, "web_search")
		tools = append(slices.Delete(slices.Clone(tools), at, at+1), map[string]any{"type": "web_search"})
	case p.xai:
		tools = slices.Clone(tools)
		tools[at] = transport.Renamed(tools[at], xaiWebSearch)
		aliases[xaiWebSearch] = "web_search"
	}
	if len(customParams) > 0 {
		p.customParams = customParams
	}
	renamed, reserved := transport.Reserved(tools, slices.Concat(p.spec.ReservedTools, p.hosted.ReservedTools))
	maps.Copy(aliases, reserved)
	if !p.codex {
		return renamed, aliases, nil
	}
	neutral := make([]map[string]any, len(renamed))
	for i, tool := range renamed {
		clean, err := neutralizeAll(tool)
		if err != nil {
			return nil, nil, err
		}
		neutral[i], _ = clean.(map[string]any)
		name, _ := tool["name"].(string)
		if sent, _ := neutral[i]["name"].(string); sent != name {
			aliases[sent] = cmp.Or(aliases[name], name)
			delete(aliases, name)
		}
	}
	return neutral, aliases, nil
}

// developer inserts the system prompt as a leading developer message after any compaction checkpoints.
func developer(body map[string]any, prompt string, kept bool) {
	items, ok := body["input"].([]any)
	if !ok || strings.TrimSpace(prompt) == "" {
		return
	}
	if !kept {
		delete(body, "instructions")
	}
	if slices.ContainsFunc(items, func(item any) bool {
		entry, _ := item.(map[string]any)
		return entry != nil && (entry["type"] == nil || entry["type"] == "message") && entry["role"] == "developer"
	}) {
		return
	}
	at := 0
	for at < len(items) && checkpoint(items[at]) {
		at++
	}
	item := map[string]any{"type": "message", "role": "developer", "content": []map[string]any{{"type": "input_text", "text": prompt}}}
	body["input"] = slices.Insert(slices.Clone(items), at, any(item))
}

// reasoning resolves the reasoning effort and whether reasoning is enabled for the model.
func (c *client) reasoning(p *prepared, model string) (string, bool) {
	facts, ask := p.call.Facts, p.call.Ask
	if !ask.Set {
		ask = provider.Ask{Set: true, Effort: cmp.Or(facts.Reasoning.Default, "medium")}
	}
	reasoned := facts.Reasoned(ask, provider.ResponsesFields)
	switch {
	case !reasoned.Send:
		if ask.Off && !facts.TurnsOff(provider.ResponsesFields) && (facts.Reasoning.Takes || !facts.Reasoning.Known) {
			if _, warned := c.r.warned.LoadOrStore(model, true); !warned {
				log.Warn().Str("model", model).Strs("efforts", facts.EffortsFor(provider.FieldReasoningObjectEffort)).
					Msg("Model always reasons and cannot disable reasoning, using default effort")
			}
		}
		return "", false
	case reasoned.Off:
		return "none", false
	case p.xai && len(facts.EffortsFor(provider.FieldReasoningObjectEffort)) == 0:
		return "", true
	}
	return reasoned.Effort, true
}

// reasoningFields builds the reasoning and include request fields.
func (c *client) reasoningFields(p *prepared, effort string, enabled, encrypted bool) map[string]any {
	include := []any{}
	if encrypted {
		include = []any{"reasoning.encrypted_content"}
	}
	fields := map[string]any{}
	profile := p.hosted.ResponsesReasoningFromProfile || p.spec.ResponsesReasoningFromProfile
	switch {
	case enabled && p.xai:
		fields["include"] = include
		if effort != "" {
			fields["reasoning"] = map[string]any{"effort": effort}
		}
	case enabled && profile:
		for _, spec := range []provider.Spec{p.spec, p.hosted} {
			if spec.ReasoningPayload != nil {
				if payload := spec.ReasoningPayload(p.call); payload != nil {
					reasoning := maps.Clone(payload)
					reasoning["summary"] = "auto"
					fields["reasoning"] = reasoning
				}
				break
			}
		}
	case enabled:
		reasoning := map[string]any{"summary": "auto"}
		if effort != "" {
			reasoning["effort"] = effort
		}
		if p.allTurns {
			reasoning["context"] = "all_turns"
		}
		fields["reasoning"] = reasoning
		fields["include"] = include
	case !profile && !p.xai:
		fields["include"] = []any{}
		if effort == "none" {
			fields["reasoning"] = map[string]any{"effort": "none"}
		}
	}
	return fields
}

// cacheRetention resolves the prompt_cache_retention value from spec settings or cache duration policy.
func (c *client) cacheRetention(cfg *config.Config, request *provider.Request, spec, hosted provider.Spec) string {
	if retention := cmp.Or(spec.CacheRetention, hosted.CacheRetention); retention != "" {
		return retention
	}
	if c.r.registry.CacheTime(cfg, request, c.route) == transportconfig.CacheLong {
		return "24h"
	}
	return ""
}
