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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	codexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexresponses/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/internal/transport"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// xaiWebSearch is the web_search tool name on xAI when the user's own search backend runs the search, because xAI reserves the name
// web_search for its built-in search
const xaiWebSearch = "icebath_web_search"

// One request shaped for the Responses API
type prepared struct {
	request *provider.Request
	route   provider.Route
	call    *provider.Call
	spec    provider.Spec
	// Kind claiming the address, the route's own when none does
	hosted   provider.Spec
	settings config.View
	cfg      *config.Config
	// ChatGPT's Codex backend, xAI's Responses API
	codex, xai bool
	// The model ID that the body sends, and the issuer key that ties encrypted reasoning blobs to this endpoint
	model, issuer string
	body          map[string]any
	header        http.Header
	url           string
	aliases       map[string]string
	tokens        int
	limits        transport.Limits
	refused       transport.Refused
	// The facts known about the model, which the replies and refusals to this request extend
	knowledge *transport.Model
	// The body asks for every turn's reasoning, which a model may refuse
	allTurns bool
	// The address is OpenAI's own Codex backend, whose identity headers win over any header that replaced them
	official bool
	// The body goes compressed, as the official Codex backend takes it unless the compression setting is off
	compress bool
	// The body asks for the flex tier, which answers later than the usual one
	flex bool
	// Digests of the encrypted reasoning and compaction blobs the body replays
	replayed map[string]bool
	// Digests of the blobs of the request's messages the body leaves out because the endpoint and model refused them
	withheld map[string]bool
	// Tool call text leaked into a reply is taken for a call the model failed to make, which only the agent's own requests go on from
	recovering bool
	// Requests a provider may spread the extra_body output budget over, which the silence limit of the whole call is multiplied by
	hops int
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

// kinds returns the route's kind, as kind does, and the kind claiming the route's address, the route's own when none does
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

// backend reports whether the route's address is ChatGPT's Codex backend: OpenAI's own, or an address the route's kind or the kind
// claiming it issues the backend's reasoning blobs for
func (c *client) backend(spec, hosted provider.Spec) bool {
	return hosted.ResponsesIssuer == "codex_backend" || spec.ResponsesIssuer == "codex_backend" || provider.OfficialCodex(c.route.BaseURL)
}

// shape returns the request with what its body is built from: the route's kind and the kind claiming its address, which API at the
// address it goes to and the issuer of its reasoning blobs, the provider's settings, the facts known about its model and the call the kind
// hooks receive. known is nil to read the current facts from the models host
func (c *client) shape(ctx context.Context, request *provider.Request, known *transport.Model) *prepared {
	cfg := cmp.Or(request.Config, c.r.config)
	spec, hosted := c.kinds(cfg)
	settings := cfg.View(providerconfig.Key).View(c.route.Provider)
	p := &prepared{request: request, route: c.route, spec: spec, hosted: hosted, settings: settings, cfg: cfg}
	p.official = provider.OfficialCodex(c.route.BaseURL)
	p.codex = c.backend(spec, hosted)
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

// prepare builds the request from the facts known about its model. After a refusal teaches icebath something, the rebuild passes the
// updated facts in known. Otherwise prepare reads the current facts from the models host.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	p := c.shape(ctx, request, known)
	cfg, spec, hosted, settings, model := p.cfg, p.spec, p.hosted, p.settings, p.call.Model
	known = p.knowledge
	if provider.ModeForURL(c.route.BaseURL) == provider.ModeChatCompletions {
		return nil, fmt.Errorf("%s takes only chat completions requests, so icebath did not send a responses request. Set its request format to chat completions in /providers.", cmp.Or(spec.Label(), c.route.Provider))
	}

	instructions, payload := "", request.Messages
	if len(payload) > 0 && payload[0].GetRole() == sessionsv1.Role_ROLE_SYSTEM {
		instructions, payload = strings.TrimSpace(payload[0].GetText()), payload[1:]
	}
	instructions = cmp.Or(instructions, provider.Persona)
	sanitize := func(s string) string { return s }
	if p.codex {
		sanitize = neutralize
	}
	// Native compaction goes only where a source says the provider compacts a conversation itself, and never to a kind that refuses it
	_, compaction := request.Extra["context_management"]
	compaction = compaction && !hosted.ResponsesNoNativeCompaction && known.Facts.Compacts == provider.Yes
	verdicts := replayKey(request.SessionID, p.issuer, p.model)
	encrypted := !c.r.off(verdicts) && !((spec.ResponsesToolReasoningOff || hosted.ResponsesToolReasoningOff) && afterTools(payload))
	p.replayed, p.withheld = map[string]bool{}, map[string]bool{}
	newest := encrypted && (spec.ResponsesNewestReasoning || hosted.ResponsesNewestReasoning)
	rules := replayRules{issuer: p.issuer, model: p.model, account: accountOf(c.route), encrypted: encrypted, ids: !hosted.ResponsesDropReplayItemIDs, compaction: compaction,
		typed: p.issuer == "codex_backend", sanitize: sanitize, newestOnly: newest, replayed: p.replayed, withheld: p.withheld,
		refused: func(digest string) bool { return c.r.refusedBlob(verdicts, digest) }, warned: &c.r.crossWarned, raster: c.r.raster}
	items, sources, err := input(ctx, payload, rules)
	if errors.Is(err, errVideo) {
		return nil, &provider.APIError{Provider: c.route.Provider, Model: p.model, Kind: provider.ErrInvalidRequest, Own: true, Err: err,
			Message: fmt.Sprintf("%s can't take video in a message. Pick a model that reads video, or remove the video.", p.model)}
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
	// A kind that pins a conversation's prompt cache to a server slot takes the cache key only beside the slot header, as does an aggregator
	// serving a model of such a kind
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
	// A listing that states the model does not support text verbosity leaves the field out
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
	// A request that asks no cap takes the kind's, which every route but the Codex backend is sent: that one refuses the field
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
	// The fields the kind adds for the request, then the provider's own extra_body fields and its model's over them, go under the request's
	// own fields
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
	for k, v := range request.Extra {
		switch k {
		case "extra_body":
			if nested, ok := v.(map[string]any); ok {
				maps.Copy(body, nested)
			}
		case "extra_headers":
			if table, ok := v.(map[string]any); ok {
				for name, value := range table {
					headers[name] = fmt.Sprint(value)
				}
			}
		case "context_management":
			if compaction {
				body[k] = v
			}
		default:
			body[k] = v
		}
	}
	body["model"] = p.model
	if given, ok := body["instructions"].(string); ok {
		body["instructions"] = sanitize(given)
	}
	// A model whose facts say it bills top-level instructions uncached on every step reads the system prompt as a leading developer message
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
		// The backend matches its prompt cache inside one session_id alone, so the subagents of a session send the scope they share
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
	p.refused = transport.Refused{Route: c.route, Model: model, Spec: spec, Classify: request.Classify, Sent: body, Known: known}
	return p, nil
}

// headers builds the request headers in this order: the icebath user agent, the route headers, the headers that the kind and the kind
// claiming the route address set for the request, the extra request headers, the headers that every request to the provider carries, and
// the credential. On the official Codex backend, headers sets the kind headers again so the kind identity wins over any header that
// replaced it. It returns a user-facing error for an added provider header that cannot be sent.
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

// tools converts the request tools to the Responses API tool format. It swaps web_search for the provider's built-in server side search
// when the user's search backend is that provider's search, or on xAI when the search backend setting is empty. On xAI with another
// search backend, it sends web_search under another name, because xAI reserves the name for its built-in search. It also renames tools
// with names that the kind reserves for its own tools, and returns a map from each sent name to the original tool name. On the Codex
// backend every text of a tool has Harmony's reserved tokens neutralized, and a schema key that holds one is refused.
func (c *client) tools(p *prepared, defs []map[string]any) ([]map[string]any, map[string]string, error) {
	var tools []map[string]any
	for _, def := range defs {
		function, _ := def["function"].(map[string]any)
		name, _ := function["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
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
		description, _ := function["description"].(string)
		tools = append(tools, map[string]any{"type": "function", "name": name, "description": description, "strict": strict, "parameters": parameters})
	}
	aliases := map[string]string{}
	at := slices.IndexFunc(tools, func(tool map[string]any) bool { return tool["name"] == "web_search" })
	backend := strings.ToLower(strings.TrimSpace(p.request.WebSearch))
	switch {
	case at < 0:
	case p.xai && (backend == "" || backend == "xai"), p.codex && backend == "openai-native":
		tools = append(slices.Delete(slices.Clone(tools), at, at+1), map[string]any{"type": "web_search"})
	case p.xai:
		tools = slices.Clone(tools)
		tools[at] = transport.Renamed(tools[at], xaiWebSearch)
		aliases[xaiWebSearch] = "web_search"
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

// Puts the system prompt in a leading developer message, after the compaction checkpoints that lead the input, unless the input holds a
// developer message already. The top-level instructions go, unless the request set them itself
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

// reasoning returns the reasoning effort for a request and whether the request reasons, from the facts known about the model. The effort
// is the requested effort, otherwise the provider default, otherwise medium. When a source or a refusal lists the efforts that the model
// accepts, the effort moves onto one of those efforts, and otherwise it is sent unchanged. The request has no reasoning field when a
// source says the model does not reason, or after the provider refused the field. On xAI the effort is sent only when a source lists the
// efforts that the model accepts. Reasoning is off when the user turns it off and the model can turn its reasoning off.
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
					Msg("A model's reasoning could not be turned off, because the model always reasons, so its default effort stays on")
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

// reasoningFields returns the body's reasoning and include fields. It asks for the effort with a summary and for the encrypted reasoning
// back, and for every turn's reasoning where the kind takes it and the model keeps reasoning. On xAI, it asks for the encrypted reasoning, and
// for the effort when the model accepts an effort. For other kinds, it sets the kind's own reasoning field when the kind defines that
// field, to none or to effort none when reasoning is off.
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

// cacheRetention returns the prompt cache retention for a request: the one the kind or the kind claiming the address asks for, otherwise a
// day when the request's prompt is cached for the longer time, as the cache duration setting, the automatic tier and the route's ceiling
// decide. When the provider refuses the field, later requests for the model leave it out. Otherwise cacheRetention returns an empty
// string, so the endpoint default applies.
func (c *client) cacheRetention(cfg *config.Config, request *provider.Request, spec, hosted provider.Spec) string {
	if retention := cmp.Or(spec.CacheRetention, hosted.CacheRetention); retention != "" {
		return retention
	}
	if c.r.registry.CacheTime(cfg, request, c.route) == transportconfig.CacheLong {
		return "24h"
	}
	return ""
}
