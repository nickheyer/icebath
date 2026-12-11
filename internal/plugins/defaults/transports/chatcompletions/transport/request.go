package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// prepared stores the resolved request payload, headers, provider specs, and tracking metadata for one request.
type prepared struct {
	request *provider.Request
	call    *provider.Call
	spec    provider.Spec
	// Provider spec claiming the base URL, which can differ from spec for custom providers pointing at known hosts.
	hosted provider.Spec
	body   map[string]any
	url    string
	header http.Header
	tokens int
	// Number of output budget hops across extra_body settings, used to scale non-streaming stale timeouts.
	hops int
	// Maps sent tool aliases back to original tool names.
	aliases map[string]string
	limits  transport.Limits
	refused transport.Refused
	// Mutable model facts updated from responses and refusals.
	known *transport.Model
	// Provider-declared opaque and reasoning text carrier fields across registered specs.
	opaque, texts []string
	// Server supports streaming prompt progress notifications and remains in streaming mode.
	progress bool
	// Server supports /apply-template and /tokenize for request token counting.
	templated    bool
	nativeGemini bool
	// Target server is local to this machine or LAN.
	local    bool
	settings config.View
}

// kind resolves the provider spec from the route, active instance, or registry.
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

// prepare shapes the request using known model facts or current facts from the models registry.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// shape initializes the prepared metadata, provider specs, and call context before building the payload.
func (c *client) shape(ctx context.Context, request *provider.Request, known *transport.Model) *prepared {
	cfg := cmp.Or(request.Config, c.r.config)
	if known == nil {
		known = transport.Know(ctx, c.r.models, cfg, c.route, request.Model)
	}
	spec := c.kind(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	hosted := spec
	if claimed := c.r.models.Kind(c.route.BaseURL); claimed != "" && claimed != spec.Name {
		hosted, _ = c.r.providers.Spec(claimed)
	}
	// Mark EchoesReasoning in facts so refusal handling never learns to drop reasoning_content.
	if spec.EchoesReasoning || hosted.EchoesReasoning {
		known.Facts.Refuse(transport.EchoField(reasoningContent), provider.RemedyOn)
	}
	local := c.route.Local || models.Local(c.route.BaseURL)
	p := &prepared{request: request, spec: spec, hosted: hosted, settings: settings, known: known, local: local, hops: 1,
		nativeGemini: provider.ModeAt(c.route.BaseURL, spec, hosted) == provider.ModeGeminiNative}
	call := &provider.Call{Context: ctx, Route: c.route, Model: request.Model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Images: images(request.Messages), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts, Fresh: request.Fresh, DataUse: request.DataUse}
	call.Window = func() int {
		window := known.Facts.Window
		if !local || window <= 0 {
			return 0
		}
		if limit, set := c.r.models.WindowSet(cfg, known.Route()); set && limit > 0 && window > limit {
			window = limit
		}
		return window
	}
	p.call = call
	for _, s := range c.r.providers.Specs() {
		if s.MessageCarrierOpaque != "" && !slices.Contains(p.opaque, s.MessageCarrierOpaque) {
			p.opaque = append(p.opaque, s.MessageCarrierOpaque)
		}
		if s.MessageCarrierText != "" && !slices.Contains(p.texts, s.MessageCarrierText) {
			p.texts = append(p.texts, s.MessageCarrierText)
		}
	}
	return p
}

// server detects whether the target server supports prompt progress streaming and chat-template token counting.
func (c *client) server(ctx context.Context, p *prepared) (progress, templated bool) {
	progress = p.spec.ProgressStream || p.hosted.ProgressStream
	templated = p.spec.TemplateCount || p.hosted.TemplateCount
	if progress && templated || !p.local {
		return progress, templated
	}
	cfg := p.call.Config
	kind := c.r.models.ServerType(models.Routed(ctx, cfg, c.route), cfg, c.route.BaseURL, c.route.ModelsKeyForm().Headers(c.route.APIKey))
	if kind == "" {
		return progress, templated
	}
	probed, ok := c.r.providers.Spec(kind)
	return progress || ok && probed.ProgressStream, templated || ok && probed.TemplateCount
}

// build constructs the request body, headers, timeouts, and refusal state; usual strips service tier fields for fallback retries.
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	p := c.shape(ctx, request, known)
	cfg, spec, hosted, settings, call, known := p.call.Config, p.spec, p.hosted, p.settings, p.call, p.known
	p.progress, p.templated = c.server(ctx, p)
	call.Ask = request.Reasoning.Ask()
	if !call.Ask.Set {
		call.Ask = c.defaulted(spec, call)
	}
	call.Ask = call.Ask.Clamped(provider.Efforts)

	caching := c.r.registry.Caching(cfg, request, c.route, known.Facts)
	messages, planned := caching.Plan(c.messages(p), request.Tools)
	if spec.Messages != nil {
		messages = spec.Messages(call, messages)
	}
	messages = transport.Alternate(transport.Roles(developer(messages, known.Facts), known.Facts), known.Facts)
	known.Marked = caching.On
	tools, aliases := c.tools(p, planned)
	p.aliases = aliases
	body := map[string]any{"model": request.Model, "messages": messages}
	if temperature := spec.Temperature(known.Facts, request.Temperature); temperature != nil {
		body["temperature"] = *temperature
	}
	if len(tools) > 0 && known.Facts.Tools != provider.No {
		body["tools"] = tools
	}
	limit := request.MaxTokens
	if spec.OutputCap != nil {
		limit = spec.OutputCap(call, limit)
	} else if limit <= 0 {
		limit = spec.DefaultMaxTokens
	}
	// Use the spec's cap field or fallback to the hosted spec before applying learned renames.
	capField := cmp.Or(spec.CapField, hosted.CapField, "max_tokens")
	if limit > 0 {
		body[capField] = known.OutputCap(limit, 0)
	}
	extra, top := map[string]any{}, map[string]any{}
	if spec.ExtraBody != nil {
		maps.Copy(extra, spec.ExtraBody(call))
	}
	if spec.Shape != nil {
		shaped, over := spec.Shape(call)
		maps.Copy(extra, shaped)
		maps.Copy(top, over)
	}
	headers := headerTable(top["extra_headers"])
	delete(top, "extra_headers")
	// Pin prompt cache slot affinity for routes configured with slot keys.
	if slot := c.r.registry.SlotKeyed(c.route, known.Facts); slot != "" {
		if key := slotKey(call); key != "" {
			headers[slot] = key
		}
	}
	maps.Copy(body, top)
	if format := request.Format; format != nil && !slices.Contains(spec.UnsupportedResponseFormats, "json_schema") {
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": format.Name, "schema": format.Schema,
			"strict": format.Strict}}
	}
	// Layer provider settings and per-request extra_body over spec defaults.
	provided := transport.ExtraBody(settings, request.Model)
	nested, _ := request.Extra["extra_body"].(map[string]any)
	maps.Copy(extra, provided)
	maps.Copy(extra, nested)
	if p.nativeGemini {
		maps.DeleteFunc(extra, func(key string, _ any) bool {
			return key != "thinking_config" && key != "thinkingConfig" && key != "max_output_tokens"
		})
	}
	// Drop extra_body fields when the model facts forbid extra_body.
	if !known.Facts.Sends("extra_body") {
		clear(extra)
	}
	maps.Copy(body, extra)
	for key, value := range request.Extra {
		if key == "extra_headers" {
			maps.Copy(headers, headerTable(value))
			continue
		}
		if _, table := value.(map[string]any); key != "extra_body" || !table {
			body[key] = value
		}
	}
	// Strip refused service tiers, or all tier fields when retrying on the standard tier.
	if tier := known.Facts.AskedTier(body); usual || tier != "" && known.Facts.TierRefused(provider.ModeChatCompletions, tier) {
		body = known.Facts.WithoutTier(body)
		if left, ok := known.Facts.WithoutTier(map[string]any{"extra_headers": headers})["extra_headers"].(map[string]string); ok {
			headers = left
		}
	}
	if sent, ok := body[capField].(int); ok && thinks(body) && known.Facts.MaxOutput > sent {
		body[capField] = known.Facts.MaxOutput
	}
	if key, ok := body["prompt_cache_key"]; ok {
		if b := transport.BoundedKey(cast.ToString(key)); b != "" {
			body["prompt_cache_key"] = b
		} else {
			delete(body, "prompt_cache_key")
		}
	} else if known.Facts.CacheKey.Or(spec.SupportsPromptCacheKey || hosted.SupportsPromptCacheKey) {
		if key := transport.CacheKey(instructions(messages), tools, call.Scope); key != "" {
			body["prompt_cache_key"] = key
		}
	}
	if _, plain := c.r.grammarless.Load(c.base()); plain {
		body, _ = grammarless(body)
	}
	body = known.Facts.ApplyRefused(body)
	// Compute output hops only when extra_body configures max_output_tokens.
	if _, budgeted := extra["max_output_tokens"]; budgeted {
		p.hops = transport.OutputHops(map[string]any{"max_output_tokens": body["max_output_tokens"]})
	}
	p.body = body
	p.tokens = known.Tokens(body)

	address, err := transport.Endpoint(c.route.BaseURL, "/chat/completions")
	if err != nil {
		return nil, err
	}
	p.url = address
	header, err := c.headers(p, cfg, settings, headers)
	if err != nil {
		return nil, err
	}
	p.header = header
	p.limits = transport.Limits{Config: cfg, Settings: settings, Model: request.Model, Local: p.local, Tokens: p.tokens, Deadline: request.Deadline,
		Floor: known.Floor()}
	p.refused = transport.Refused{Route: c.route, Model: request.Model, Spec: spec, Kinds: c.r.providers, Classify: request.Classify, Sent: body,
		Known: known}
	return p, nil
}

// developer converts a leading system role to developer when DeveloperInstructions is enabled, before role-refusal rewrites.
func developer(messages []map[string]any, facts provider.Facts) []map[string]any {
	if facts.DeveloperInstructions != provider.Yes || len(messages) == 0 || messages[0]["role"] != "system" {
		return messages
	}
	out := slices.Clone(messages)
	out[0] = maps.Clone(messages[0])
	out[0]["role"] = "developer"
	return out
}

// thinks reports whether the body enables thinking tokens that count against the output cap.
func thinks(body map[string]any) bool {
	configs := []any{body["thinking_config"], body["thinkingConfig"]}
	if google, ok := body["google"].(map[string]any); ok {
		configs = append(configs, google["thinking_config"], google["thinkingConfig"])
	}
	if nested, ok := body["extra_body"].(map[string]any); ok {
		if google, ok := nested["google"].(map[string]any); ok {
			configs = append(configs, google["thinking_config"], google["thinkingConfig"])
		}
	}
	for _, config := range configs {
		thinking, ok := config.(map[string]any)
		if !ok || len(thinking) == 0 {
			continue
		}
		level := strings.ToLower(cmp.Or(transport.Text(thinking["thinking_level"]), transport.Text(thinking["thinkingLevel"])))
		budget, budgeted := thinking["thinking_budget"], true
		if budget == nil {
			budget, budgeted = thinking["thinkingBudget"], thinking["thinkingBudget"] != nil
		}
		switch {
		case level != "":
			if level != "none" {
				return true
			}
		case budgeted:
			if n, ok := budget.(int); ok && n != 0 {
				return true
			}
			if n, ok := budget.(float64); ok && n != 0 {
				return true
			}
		case thinking["include_thoughts"] != false && thinking["includeThoughts"] != false:
			return true
		}
	}
	return false
}

// defaulted returns the spec default reasoning ask unless model facts indicate the model does not support reasoning.
func (c *client) defaulted(spec provider.Spec, call *provider.Call) provider.Ask {
	if spec.DefaultReasoning == nil {
		return provider.Ask{}
	}
	ask := spec.DefaultReasoning(call)
	if !ask.Set {
		return ask
	}
	if call.Facts.Reasoning.Known && !call.Facts.Reasoning.Takes {
		return provider.Ask{}
	}
	return ask
}

// images reports whether any message attaches an image media item.
func images(messages []*sessionsv1.Message) bool {
	return slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool {
		return slices.ContainsFunc(m.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	})
}

// instructions extracts the leading system or developer message text used to derive prompt cache keys.
func instructions(messages []map[string]any) string {
	if len(messages) == 0 || messages[0]["role"] != "system" && messages[0]["role"] != "developer" {
		return ""
	}
	if text, ok := messages[0]["content"].(string); ok {
		return text
	}
	raw, _ := json.Marshal(messages[0]["content"])
	return string(raw)
}

// headerTable extracts non-nil header values from an extra_headers map.
func headerTable(value any) map[string]string {
	out := map[string]string{}
	switch table := value.(type) {
	case map[string]string:
		maps.Copy(out, table)
	case map[string]any:
		for name, v := range table {
			if v != nil {
				out[name] = cast.ToString(v)
			}
		}
	}
	return out
}

// headers assembles request headers from the user agent, route, specs, extra provider headers, cache-bypass headers, and credentials.
func (c *client) headers(p *prepared, cfg *config.Config, settings config.View, extra map[string]string) (http.Header, error) {
	h := http.Header{}
	h.Set("User-Agent", provider.UserAgent("IcebathAgent"))
	for name, value := range c.route.Headers {
		h.Set(name, value)
	}
	if p.spec.RequestHeaders != nil {
		for name, value := range p.spec.RequestHeaders(p.call) {
			h.Set(name, value)
		}
	}
	if p.hosted.Name != p.spec.Name && p.hosted.RequestHeaders != nil {
		for name, value := range p.hosted.RequestHeaders(p.call) {
			h.Set(name, value)
		}
	}
	for name, value := range extra {
		h.Set(name, value)
	}
	if err := transport.Extra(h, cfg, p.spec, c.route, settings, p.call.Affinity, true); err != nil {
		return nil, err
	}
	if p.call.Fresh {
		uncached(h, p)
	}
	if c.route.Sign == nil {
		c.route.KeyForm().Set(h, c.route.APIKey)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	return h, nil
}

// uncached sets cache-bypass headers declared by the route and hosted provider specs.
func uncached(h http.Header, p *prepared) {
	for _, kind := range []provider.Spec{p.spec, p.hosted} {
		for name, value := range kind.ResponseCacheOff {
			h.Set(name, value)
		}
	}
}

// Separator between a parent cache scope and a fork suffix (matches transport.Forked).
const forkJoin = "::"

// slotKey returns the cache slot affinity key, preferring forked scopes over session affinity to avoid slot collisions.
func slotKey(call *provider.Call) string {
	if strings.Contains(call.Scope, forkJoin) {
		return call.Scope
	}
	return call.Affinity
}
