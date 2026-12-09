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
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// prepared is one request shaped for the wire: its body, address and headers, the call that its kind hooks receive, and the data that
// icebath needs to read its answer
type prepared struct {
	request *provider.Request
	call    *provider.Call
	spec    provider.Spec
	// The kind claiming the address. It may differ from the route kind when a user-defined provider points at a known host
	hosted provider.Spec
	body   map[string]any
	url    string
	header http.Header
	tokens int
	// The original tool name for each sent tool name
	aliases map[string]string
	limits  transport.Limits
	refused transport.Refused
	// The facts known about the model, which the replies and refusals to this request extend
	known *transport.Model
	// Fields the kinds declare their replies carry beside the text, opaque ones and those holding reasoning
	opaque, texts []string
	llamacpp      bool
	nativeGemini  bool
	settings      config.View
}

// kind returns the route kind that the provider instance resolved with its settings, otherwise the kind that the provider plugin
// registers for the route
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

// llamacppNames lists the provider names that identify a llama.cpp server
var llamacppNames = []string{"llamacpp", "llama.cpp", "llama-cpp"}

// prepare shapes the request for the wire from the facts known about its model. After a refusal teaches icebath something, the rebuild
// passes the updated facts in known. Otherwise prepare reads the current facts from the models host.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// build shapes the request as prepare does. A request sent again at the usual tier passes usual, and then none of its fields asks for a
// tier
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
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
	local := c.route.Local || models.Local(c.route.BaseURL)
	p := &prepared{request: request, spec: spec, hosted: hosted, nativeGemini: provider.NativeGemini(c.route.BaseURL), settings: settings,
		known: known}
	p.llamacpp = slices.Contains(llamacppNames, strings.ToLower(c.route.Provider)) ||
		slices.Contains(llamacppNames, strings.ToLower(c.route.Spec)) ||
		local && c.r.models.ServerType(models.Routed(ctx, cfg, c.route), cfg, c.route.BaseURL, c.route.ModelsKeyForm().Headers(c.route.APIKey)) == "llamacpp"
	call := &provider.Call{Context: ctx, Route: c.route, Model: request.Model, Settings: settings, Config: cfg, SessionID: request.SessionID, Source: request.Source,
		Scope: transport.Scope(request), Affinity: transport.Affinity(ctx, request), Images: images(request.Messages), UserTurn: request.UserTurn,
		Kind: c.r.providers.Spec, Facts: known.Facts}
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
	call.Ask = request.Reasoning.Ask()
	if !call.Ask.Set {
		call.Ask = c.defaulted(spec, call)
	}
	call.Ask = call.Ask.Clamped(provider.Efforts)
	for _, s := range c.r.providers.Specs() {
		if s.MessageCarrierOpaque != "" && !slices.Contains(p.opaque, s.MessageCarrierOpaque) {
			p.opaque = append(p.opaque, s.MessageCarrierOpaque)
		}
		if s.MessageCarrierText != "" && !slices.Contains(p.texts, s.MessageCarrierText) {
			p.texts = append(p.texts, s.MessageCarrierText)
		}
	}

	caching := c.r.registry.Caching(cfg, request, c.route, known.Facts)
	messages, planned := caching.Plan(c.messages(p, cfg), request.Tools)
	if spec.Messages != nil {
		messages = spec.Messages(call, messages)
	}
	messages = transport.Roles(messages, known.Facts)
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
	capField := c.capField()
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
	maps.Copy(body, top)
	if format := request.Format; format != nil && !slices.Contains(spec.UnsupportedResponseFormats, "json_schema") {
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": format.Name, "schema": format.Schema,
			"strict": format.Strict}}
	}
	// The fields the provider's settings add go over the kind's, and the request's own go over them
	provided := transport.ExtraBody(settings, request.Model)
	nested, _ := request.Extra["extra_body"].(map[string]any)
	maps.Copy(extra, provided)
	maps.Copy(extra, nested)
	if p.nativeGemini {
		maps.DeleteFunc(extra, func(key string, _ any) bool {
			return key != "thinking_config" && key != "thinkingConfig" && key != "max_output_tokens"
		})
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
	// A tier the provider refused for the model, or any tier once the request goes again at the usual one, is left out whichever source
	// asked it: the kind's fields, the provider's extra_body, the request's own or those it nests in extra_body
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
	} else if spec.SupportsPromptCacheKey || httpx.BaseHost(c.route.BaseURL) == "api.openai.com" {
		if key := transport.CacheKey(instructions(messages), tools, call.Scope); key != "" {
			body["prompt_cache_key"] = key
		}
	}
	if _, plain := c.r.grammarless.Load(c.base()); plain && p.llamacpp {
		body, _ = grammarless(body)
	}
	body = known.Facts.ApplyRefused(body)
	p.body = body
	p.tokens = transport.Tokens(body)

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
	p.limits = transport.Limits{Config: cfg, Settings: settings, Model: request.Model, Local: local, Tokens: p.tokens, Deadline: request.Deadline,
		Floor: known.Floor()}
	p.refused = transport.Refused{Route: c.route, Model: request.Model, Spec: spec, Classify: request.Classify, Sent: body}
	return p, nil
}

// thinks reports whether the body asks for thoughts that count against its output cap, for example through a thinking config that enables
// thoughts. The caller then raises the cap to the model's maximum output.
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

// defaulted returns the reasoning for a request without a reasoning setting: the kind default, unless a source says the model does not
// reason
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

// Whether the request carries pictures
func images(messages []*sessionsv1.Message) bool {
	return slices.ContainsFunc(messages, func(m *sessionsv1.Message) bool {
		return slices.ContainsFunc(m.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	})
}

// instructions returns the text of the leading system or developer message. Prompt cache keys come from this text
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

// capField returns the field for the output cap: max_completion_tokens on the OpenAI and Azure APIs, which accept it for every model,
// otherwise the plain max_tokens. A provider refusal that requires the other field renames max_tokens to that field.
func (c *client) capField() string {
	if httpx.BaseHost(c.route.BaseURL) == "api.openai.com" || httpx.BaseHostMatches(c.route.BaseURL, "openai.azure.com") {
		return "max_completion_tokens"
	}
	return "max_tokens"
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
				out[name] = cast.ToString(v)
			}
		}
	}
	return out
}

// headers builds the request headers in this order: the icebath user agent, the route headers, the kind headers, the headers from the kind
// claiming the route address, the extra transport and provider headers, the session affinity header, then the credential. It returns a
// user-facing error for an added provider header that cannot be sent.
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
	if c.route.Sign == nil {
		c.route.KeyForm().Set(h, c.route.APIKey)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json, text/event-stream")
	return h, nil
}
