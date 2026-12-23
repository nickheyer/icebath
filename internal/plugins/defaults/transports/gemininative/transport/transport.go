package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// tokenSends caps retries for a single continuation token after stream drops.
const tokenSends = 3

// User-facing guidance appended to specific Google API errors.
const (
	freeTier = "\n\nYour Google API key is on the free tier, which allows only a few hundred requests a day. Because the agent sends multiple " +
		"requests per message, free-tier quota runs out quickly.\nEnable billing on your Google Cloud project and create a new key: " +
		"https://aistudio.google.com/apikey"
	standardKey = "\n\nGoogle rejected this API key type, and signing in is not required instead. Since June 19, 2026, Google has deprecated " +
		"older Standard Google Cloud keys for Gemini, and since September 2026 none work.\nOpen https://aistudio.google.com/api-keys, verify " +
		"the key type, and create a new Gemini API key. Set GEMINI_API_KEY or GOOGLE_API_KEY in your keys file, remove any stale shell " +
		"exports, and restart icebath. Details: https://ai.google.dev/gemini-api/docs/api-key"
	expressOnStudio = "\n\nGoogle issues keys starting with AQ. for both Google AI Studio and Vertex AI express mode, and each endpoint " +
		"rejects keys from the other.\nIf this key is from Google Cloud or Vertex express mode, set the provider Base URL or " +
		"GEMINI_BASE_URL to https://aiplatform.googleapis.com/v1beta1."
	studioOnExpress = "\n\nIf this AQ. key came from Google AI Studio (https://aistudio.google.com/apikey), it only works with " +
		"generativelanguage.googleapis.com. Clear the provider's aiplatform Base URL to use that endpoint."
	missingKey = "Gemini requires an API key. Connect Google AI Studio in /providers, or set GOOGLE_API_KEY or GEMINI_API_KEY in your keys " +
		"file.\nGet a key at https://aistudio.google.com/app/apikey."
)

type registrant struct {
	builder   *chat.Builder
	providers *provider.Registry
	pool      transport.Pool
}

// fieldStandIns tracks whether strict tool object schemas require placeholder properties.
const fieldStandIns = "tools.functionDeclarations.parameters.required"

// chatFields lists Chat Completions keys applied before translating to generateContent.
var chatFields = []string{"service_tier", "tool_choice", "thinking_config", "thinkingConfig", "max_tokens", "max_completion_tokens",
	"max_output_tokens", "temperature", "top_p", "stop", "response_format"}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{builder: chat.NewBuilder(registry, cfg, providers, m), providers: providers})
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeGeminiNative: func(route provider.Route) (provider.Client, error) {
			if spec, assist := r.assisted(route); assist != nil {
				if strings.TrimSpace(route.APIKey) == "" {
					return nil, fmt.Errorf("%s requires a signed-in Google account. Sign in via /providers.",
						cmp.Or(spec.DisplayName, route.Provider))
				}
				base, err := assistBase(route, spec, assist)
				if err != nil {
					return nil, err
				}
				return &client{r: r, route: route, base: base, assist: assist}, nil
			}
			if route.Auth != provider.AuthGCPOAuth && strings.TrimSpace(route.APIKey) == "" {
				return nil, errors.New(missingKey)
			}
			base, err := r.nativeBase(route)
			if err != nil {
				return nil, err
			}
			return &client{r: r, route: route, base: base}, nil
		},
	}
}

// assistVersion matches a Code Assist API version segment such as v1internal or v1alpha, compiled on first use.
var assistVersion = lazyRegexp(`(?i)^v\d+(?:alpha|beta|internal)?\d*$`)

// assistBase returns the Code Assist base URL for route. A provider kind that declares a rewrite supplies the base; otherwise the route
// address, or the kind's own default address when the route has none, gets /v1internal when it names no API version.
func assistBase(route provider.Route, spec provider.Spec, assist *provider.Assist) (string, error) {
	if assist.Base != nil {
		return assist.Base(route.BaseURL), nil
	}
	trimmed := strings.TrimRight(cmp.Or(strings.TrimSpace(route.BaseURL), strings.TrimSpace(spec.BaseURL)), "/")
	if trimmed == "" {
		return "", fmt.Errorf("%s has no Base URL to send Code Assist requests to. Set its Base URL in /providers.",
			cmp.Or(spec.DisplayName, route.Provider))
	}
	if assistVersion().MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:]) {
		return trimmed, nil
	}
	return trimmed + "/v1internal", nil
}

// versionSegment matches an API version path segment such as v1 or v1beta, compiled on first use.
var versionSegment = lazyRegexp(`(?i)^v\p{Nd}+(?:alpha|beta)?\p{Nd}*$`)

// openaiSuffix matches the /openai suffix of an OpenAI-compatible endpoint, including the Turkish dotted and dotless i, compiled on
// first use.
var openaiSuffix = lazyRegexp(`(?i)/opena[i\x{130}\x{131}]\z`)

// nativeBase returns the generateContent base URL for route. An empty address falls back to the default address of the route's provider
// kind. A provider kind that declares a rewrite for the address supplies the base; otherwise the /openai suffix is removed and v1beta is
// added when the address names no API version.
func (r *registrant) nativeBase(route provider.Route) (string, error) {
	address := route.BaseURL
	if strings.TrimSpace(address) == "" && r.providers != nil {
		if spec, ok := r.providers.Spec(route.Spec); ok {
			address = spec.BaseURL
		}
	}
	if r.providers != nil {
		if rewrite := r.providers.Claim(address).Base; rewrite != nil {
			return rewrite(address), nil
		}
	}
	trimmed := strings.TrimRight(openaiSuffix().ReplaceAllString(strings.TrimRight(jsonx.PyStrip(address), "/"), ""), "/")
	if trimmed == "" {
		return "", fmt.Errorf("%s has no Base URL to send native Gemini requests to. Set its Base URL in /providers.", route.Provider)
	}
	if versionSegment().MatchString(trimmed[strings.LastIndex(trimmed, "/")+1:]) {
		return trimmed, nil
	}
	return trimmed + "/v1beta", nil
}

// Rebuild resets pooled connections after a transient transport failure.
func (r *registrant) Rebuild(route provider.Route) bool {
	return r.pool.Reset()
}

// assisted returns the route's provider spec and its Code Assist config, or nil for standard Gemini.
func (r *registrant) assisted(route provider.Route) (provider.Spec, *provider.Assist) {
	if route.Resolved != nil {
		return *route.Resolved, route.Resolved.Assist
	}
	if r.providers != nil {
		if spec, ok := r.providers.RouteSpec(route); ok {
			return spec, spec.Assist
		}
	}
	return provider.Spec{}, nil
}

type client struct {
	r     *registrant
	route provider.Route
	base  string
	// Code Assist configuration, or nil for standard Gemini.
	assist *provider.Assist
}

func (c *client) Route() provider.Route {
	return c.route
}

// prepared stores a translated generateContent request, optional Code Assist envelope, and headers.
type prepared struct {
	built    *chat.Built
	model    string
	request  map[string]any
	header   http.Header
	envelope map[string]any
	thoughts bool
	// True when tool schemas include placeholder required properties.
	placed bool
}

// service returns the Gemini service identifier for this route.
func (p *prepared) service() string {
	spec, hosted := p.built.Kinds()
	return cmp.Or(hosted.GeminiService, spec.GeminiService)
}

// prepare builds a generateContent request using known model facts.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// build translates request into a generateContent payload, stripping service_tier when usual is true.
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	built, err := c.r.builder.Build(ctx, c.route, request, known)
	if err != nil {
		return nil, err
	}
	body := built.Body()
	model, _ := body["model"].(string)
	model = provider.StripOwn(cmp.Or(model, request.Model), built.Refused().Spec.Names()...)
	// Code Assist requires Gemini's OpenAPI subset under parameters rather than parametersJsonSchema.
	jsonSchema := c.assist == nil && strings.HasSuffix(strings.ToLower(c.base), "/v1beta")
	thoughts := c.assist != nil && c.assist.Thinking != nil && c.assist.Thinking(built.Call())
	var schemas provider.Schemas
	if c.assist != nil && c.assist.Tools != nil {
		schemas = c.assist.Tools(built.Call())
	}
	// Add placeholder properties if empty strict object schemas were previously rejected.
	if remedy, ok := built.Known().Facts.Remedy(fieldStandIns); ok && remedy.Kind == provider.RemedyOn && schemas.Strict {
		schemas.Placeholders = true
	}
	// Apply provider/model extra_body fields before or after translation based on key.
	spec, hosted := built.Kinds()
	asked := c.asks(request.Extra, provider.ModeAt(c.route.BaseURL, spec, hosted) == provider.ModeGeminiNative)
	native := map[string]any{}
	chatBody, copied := body, false
	for key, value := range transport.ExtraBody(built.Settings(), cmp.Or(strings.TrimSpace(request.Model), c.route.Model)) {
		if !slices.Contains(chatFields, key) {
			native[key] = value
			continue
		}
		if _, own := asked[key]; own {
			continue
		}
		if !copied {
			chatBody, copied = maps.Clone(body), true
		}
		chatBody[key] = cloned(value)
	}
	facts := built.Known().Facts
	generate := generateBody(chatBody, facts, jsonSchema, thoughts, schemas)
	if len(native) > 0 {
		layer(generate, native, generateBody(asked, provider.Facts{}, jsonSchema, false, provider.Schemas{}))
	}
	if tier := facts.AskedTier(generate); usual || tier != "" && facts.TierRefused(provider.ModeGeminiNative, tier) {
		generate = facts.WithoutTier(generate)
	}
	generate = facts.ApplyRefused(generate)
	p := &prepared{built: built, model: model, request: generate, thoughts: thoughts, placed: schemas.Placeholders}
	if c.assist != nil {
		p.envelope = c.wrap(built.Call(), model, generate)
	}
	header, err := c.header(ctx, request, built)
	if err != nil {
		return nil, err
	}
	p.header = header
	return p, nil
}

// header builds HTTP headers and authentication credentials for the request.
func (c *client) header(ctx context.Context, request *provider.Request, built *chat.Built) (http.Header, error) {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	if !c.plain() {
		h.Set("Accept", "application/json")
	}
	if c.assist == nil {
		h.Set("User-Agent", provider.UserAgent("icebath-agent")+" (gemini-native)")
		h.Set("X-Goog-Api-Client", provider.UserAgent("icebath-agent"))
	}
	for name, value := range c.route.Headers {
		h.Set(name, value)
	}
	if spec := built.Refused().Spec; spec.RequestHeaders != nil {
		for name, value := range spec.RequestHeaders(built.Call()) {
			h.Set(name, value)
		}
	}
	for name, value := range headersOf(request.Extra) {
		h.Set(name, value)
	}
	if err := transport.Extra(h, built.Call().Config, built.Refused().Spec, c.route, built.Settings(), transport.Affinity(ctx, request), false); err != nil {
		return nil, err
	}
	form := c.route.KeyForm()
	if c.bearer() {
		form = provider.KeyBearer
	}
	form.Set(h, c.route.APIKey)
	return h, nil
}

// plain reports whether the route uses HTTP/1.1 without an Accept header.
func (c *client) plain() bool {
	return c.assist != nil && c.assist.Plain
}

// sender returns the pooled HTTP client for this route.
func (c *client) sender(settings config.View, connect time.Duration) *http.Client {
	if c.plain() {
		return c.r.pool.Plain(settings, connect, false)
	}
	return c.r.pool.Client(settings, connect, false)
}

// bearer reports whether authentication uses an OAuth Bearer token.
func (c *client) bearer() bool {
	return c.assist != nil || c.route.Auth == provider.AuthGCPOAuth || c.route.Auth == provider.AuthOAuth
}

// refusal classifies an HTTP error response and attaches user-facing guidance.
func (c *client) refusal(p *prepared, status int, header http.Header, data []byte) *provider.APIError {
	return c.refusalOf(p.built.Refused(), p.service(), status, header, data)
}

// refusalOf classifies an HTTP error response for a specific Gemini service.
func (c *client) refusalOf(refused transport.Refused, service string, status int, header http.Header, data []byte) *provider.APIError {
	failure := refused.HTTP(status, data, header)
	if c.assist != nil {
		return assistRefusal(failure, status, data, c.route.Resolved != nil && len(c.route.Resolved.PromptRefused) > 0)
	}
	var payload map[string]any
	_ = json.Unmarshal(data, &payload)
	object, _ := payload["error"].(map[string]any)
	state, message := strings.TrimSpace(transport.Text(object["status"])), strings.TrimSpace(transport.Text(object["message"]))
	reason := ""
	details, _ := object["details"].([]any)
	for _, d := range details {
		if detail, ok := d.(map[string]any); ok && strings.HasSuffix(transport.Text(detail["@type"]), "/google.rpc.ErrorInfo") && reason == "" {
			reason = transport.Text(detail["reason"])
		}
	}
	text := fmt.Sprintf("HTTP %d: %s", status, strings.ToValidUTF8(string(data), "�"))
	if message != "" {
		text = fmt.Sprintf("HTTP %d: %s, %s", status, cmp.Or(state, "error"), message)
	}
	probe := cmp.Or(message, string(data))
	key := strings.TrimSpace(c.route.APIKey)
	if !c.bearer() {
		lower := strings.ToLower(probe)
		switch {
		case status == 429 && strings.Contains(lower, "free_tier"):
			text += freeTier
		case status == 401 && (reason == "ACCESS_TOKEN_TYPE_UNSUPPORTED" || strings.Contains(lower, "expected oauth 2 access token")),
			status == 400 && strings.HasPrefix(key, "AIza") && (reason == "API_KEY_INVALID" || strings.Contains(lower, "api key not valid")):
			text += standardKey
		case status == 403 && strings.EqualFold(state, "PERMISSION_DENIED"):
			switch {
			case service == provider.GeminiVertex:
				text += studioOnExpress
			case service == provider.GeminiStudio && strings.HasPrefix(strings.ToUpper(key), "AQ."):
				text += expressOnStudio
			}
		}
	}
	failure.Message = text
	return failure
}

// Stream executes a request with automatic error-learning retries and flex-tier fallback.
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	var slower transport.Slower
	known := c.r.builder.Know(ctx, c.route, request)
	for asked := request; ; {
		var sent map[string]any
		response, err := transport.Resend(ctx, known, fn, func(fn provider.StreamFunc) (*provider.Response, map[string]any, error) {
			response, body, err := c.attempt(ctx, asked, known, slower.Refused(), fn)
			sent = body
			return response, body, err
		}, c.readers()...)
		if err == nil && response != nil && slower.Refused() {
			response.Refused = "flex"
		}
		if err == nil || ctx.Err() != nil {
			return response, err
		}
		// Inspect sent body so provider-configured service_tier is included.
		view := *asked
		view.Extra = sent
		again, stopped := slower.Again(ctx, err, &view, "Google's Gemini API", known, fn)
		if stopped != nil {
			return nil, stopped
		}
		if again == nil {
			return nil, err
		}
		if slower.Refused() {
			usual := *asked
			usual.Extra = known.Facts.WithoutTier(asked.Extra)
			asked = &usual
		}
	}
}

// servedTier returns the effective service tier from x-gemini-service-tier or the requested tier.
func servedTier(asked string, header http.Header) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(header.Get("x-gemini-service-tier"))), asked)
}

// jsonWithTools detects errors caused by combining responseMimeType with tools.
func jsonWithTools(failure *provider.APIError, sent map[string]any, _ provider.Facts) []transport.Lesson {
	generation, _ := sent["generationConfig"].(map[string]any)
	if _, tools := sent["tools"]; !tools || generation["responseMimeType"] == nil {
		return nil
	}
	text := strings.ToLower(failure.Message)
	if raw, err := json.Marshal(failure.Body); err == nil {
		text += " " + strings.ToLower(string(raw))
	}
	if !strings.Contains(text, "mime") || !strings.Contains(text, "function") && !strings.Contains(text, "tool") {
		return nil
	}
	return []transport.Lesson{{Field: fieldJSONWithTools, Remedy: provider.RemedyDrop}}
}

// streamArgsRefusal detects errors caused by sending toolConfig.functionCallingConfig.streamFunctionCallArguments.
func streamArgsRefusal(failure *provider.APIError, sent map[string]any, _ provider.Facts) []transport.Lesson {
	tc, _ := sent["toolConfig"].(map[string]any)
	fcc, _ := tc["functionCallingConfig"].(map[string]any)
	if fcc["streamFunctionCallArguments"] == nil {
		return nil
	}
	text := strings.ToLower(failure.Message)
	if raw, err := json.Marshal(failure.Body); err == nil {
		text += " " + strings.ToLower(string(raw))
	}
	if !strings.Contains(text, "streamfunctioncallarguments") && !strings.Contains(text, "stream_function_call_arguments") {
		return nil
	}
	return []transport.Lesson{{Field: fieldStreamToolArgs, Remedy: provider.RemedyDrop}}
}

// readers returns Gemini-specific refusal parsers.
func (c *client) readers() []transport.Reader {
	if c.assist == nil {
		return []transport.Reader{jsonWithTools, streamArgsRefusal}
	}
	return []transport.Reader{jsonWithTools, streamArgsRefusal, emptySchema}
}

// emptySchema detects rejections of strict object schemas with no required properties.
func emptySchema(failure *provider.APIError, sent map[string]any, facts provider.Facts) []transport.Lesson {
	if remedy, ok := facts.Remedy(fieldStandIns); ok && remedy.Kind == provider.RemedyOn {
		return nil
	}
	if !requiresNothing(sent) {
		return nil
	}
	text := strings.ToLower(failure.Message)
	if raw, err := json.Marshal(failure.Body); err == nil {
		text += " " + strings.ToLower(string(raw))
	}
	schema := strings.Contains(text, "parameters") || strings.Contains(text, "schema") || strings.Contains(text, "properties") ||
		strings.Contains(text, "function_declarations") || strings.Contains(text, "functiondeclarations")
	empty := strings.Contains(text, "empty") || strings.Contains(text, "required") && strings.Contains(text, "propert")
	if !schema || !empty {
		return nil
	}
	return []transport.Lesson{{Field: fieldStandIns, Remedy: provider.RemedyOn}}
}

// requiresNothing reports whether any tool declaration contains an object schema without required properties.
func requiresNothing(request map[string]any) bool {
	tools, _ := request["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		decls, _ := tool["functionDeclarations"].([]any)
		for _, d := range decls {
			decl, _ := d.(map[string]any)
			if params, ok := decl["parameters"].(map[string]any); ok && unrequired(params) {
				return true
			}
		}
	}
	return false
}

// unrequired reports whether a schema node or its children contain an object without required properties.
func unrequired(node map[string]any) bool {
	if strings.EqualFold(transport.Text(node["type"]), "object") {
		switch required := node["required"].(type) {
		case []any:
			if len(required) == 0 {
				return true
			}
		case []string:
			if len(required) == 0 {
				return true
			}
		default:
			return true
		}
	}
	properties, _ := node["properties"].(map[string]any)
	for _, raw := range properties {
		if child, ok := raw.(map[string]any); ok && unrequired(child) {
			return true
		}
	}
	if items, ok := node["items"].(map[string]any); ok && unrequired(items) {
		return true
	}
	branches, _ := node["anyOf"].([]any)
	for _, raw := range branches {
		if branch, ok := raw.(map[string]any); ok && unrequired(branch) {
			return true
		}
	}
	return false
}

// asks collects top-level and allowed extra_body fields from extra.
func (c *client) asks(extra map[string]any, native bool) map[string]any {
	asked := map[string]any{}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		for key, value := range nested {
			if !native || key == "thinking_config" || key == "thinkingConfig" || key == "max_output_tokens" {
				asked[key] = value
			}
		}
	}
	for key, value := range extra {
		if _, nested := value.(map[string]any); key != "extra_body" || !nested {
			asked[key] = value
		}
	}
	return asked
}

// headersOf extracts extra_headers from extra and nested extra_body.
func headersOf(extra map[string]any) map[string]string {
	headers := map[string]string{}
	if nested, ok := extra["extra_body"].(map[string]any); ok {
		maps.Copy(headers, headersOf(nested))
	}
	switch table := extra["extra_headers"].(type) {
	case map[string]string:
		maps.Copy(headers, table)
	case map[string]any:
		for name, value := range table {
			if value != nil {
				headers[name] = fmt.Sprint(value)
			}
		}
	}
	return headers
}

// layer merges provider extra fields into body without overwriting values explicitly set in own.
func layer(body, fields, own map[string]any) {
	for key, value := range fields {
		mine, kept := own[key]
		inner, nested := mine.(map[string]any)
		if kept && !nested {
			continue
		}
		if object, ok := value.(map[string]any); ok {
			if held, holds := body[key].(map[string]any); holds || nested {
				target := maps.Clone(held)
				if target == nil {
					target = map[string]any{}
				}
				layer(target, object, inner)
				if holds || len(target) > 0 {
					body[key] = target
				}
				continue
			}
		} else if nested {
			continue
		}
		if list, ok := value.([]any); ok {
			if held, holds := body[key].([]any); holds {
				body[key] = joined(held, list)
				continue
			}
		}
		body[key] = cloned(value)
	}
}

// joined appends elements from list that are not already present in held.
func joined(held, list []any) []any {
	out := slices.Clone(held)
	for _, entry := range list {
		if !slices.ContainsFunc(out, func(have any) bool { return reflect.DeepEqual(have, entry) }) {
			out = append(out, cloned(entry))
		}
	}
	return out
}

// cloned deep-copies nested maps and slices so shared settings are not mutated.
func cloned(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, inner := range typed {
			out[key] = cloned(inner)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, inner := range typed {
			out[i] = cloned(inner)
		}
		return out
	}
	return value
}

// attempt prepares and streams one request attempt, returning the translated request body.
func (c *client) attempt(ctx context.Context, request *provider.Request, known *transport.Model, usual bool, fn provider.StreamFunc) (
	*provider.Response, map[string]any, error) {
	p, err := c.build(ctx, request, known, usual)
	if err != nil {
		return nil, nil, err
	}
	response, err := c.streamed(ctx, p, fn)
	return response, p.request, err
}

// streamed streams the prepared request.
func (c *client) streamed(ctx context.Context, p *prepared, fn provider.StreamFunc) (*provider.Response, error) {
	timeouts := p.built.Limits().Stream(ctx)
	asked, _ := p.request["service_tier"].(string)
	if asked == "flex" {
		timeouts = timeouts.Flex()
	}
	tell := &told{fn: fn}
	watch := &transport.Watch{Timeouts: timeouts, Model: p.model, Tokens: p.built.Tokens(), Emit: tell.stream(), Known: p.built.Known()}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	defer tell.end()
	src := &source{c: c, p: p, ctx: attempt, connect: timeouts.Connect, slots: newSlots(), hops: maxHops(p.request), body: p.request,
		tell: tell}
	src.slots.thoughts = p.thoughts
	if p.placed {
		src.slots.placed = standIns(p.request)
	}
	if c.assist != nil {
		src.hops = assistLegs
	}
	stop := watch.Headers(cancel)
	first, err := src.open()
	stop()
	if err != nil {
		if halted, ok := errors.AsType[*stopped](err); ok {
			return nil, halted.err
		}
		if failure, ok := errors.AsType[*provider.APIError](err); ok {
			return nil, failure
		}
		return nil, p.built.Refused().Transport(ctx, watch.Failed(ctx, err))
	}
	src.response = first
	defer func() { src.close() }()
	chunks := p.built.Chunks(tell.stream(), first.Header, first.StatusCode)
	// Capture responseId and upstream router metadata across continuation hops.
	var id, upstream string
	handle := func(f *transport.Frame) (bool, bool, error) {
		var event map[string]any
		if json.Unmarshal([]byte(f.Data), &event) != nil {
			return false, false, nil
		}
		transport.ExactFields(event, []byte(f.Data), "args")
		transport.ExactFields(event, []byte(f.Data), "partialArgs")
		id = cmp.Or(id, strings.TrimSpace(transport.Text(event["responseId"])))
		upstream = cmp.Or(transport.Upstream(event), upstream)
		if errObj, ok := event["error"].(map[string]any); ok && len(errObj) > 0 {
			status := cmp.Or(transport.PayloadStatus(event), f.Status)
			if status >= 400 || c.assist != nil {
				return true, true, c.refusal(p, status, first.Header, []byte(f.Data))
			}
		}
		pieces, err := translate(event, p.model, src.slots)
		if err != nil {
			if refused, ok := errors.AsType[*transport.StreamError](err); ok {
				refused.Header = first.Header
			}
			return true, true, err
		}
		for _, piece := range pieces {
			stop, err := chunks.Feed(piece)
			if err != nil || stop {
				return true, true, err
			}
		}
		return true, false, nil
	}
	if err := watch.Run(ctx, src.next, handle); err != nil {
		if halted, ok := errors.AsType[*stopped](err); ok {
			return nil, halted.err
		}
		if stream, ok := errors.AsType[*transport.StreamError](err); ok {
			return nil, p.built.Refused().Stream(stream)
		}
		if _, ok := errors.AsType[*provider.APIError](err); ok {
			return nil, err
		}
		if ctx.Err() == nil && !chunks.Delivered() {
			return nil, p.built.Refused().Transport(ctx, err)
		}
		return nil, chat.Unstopped(err)
	}
	response, err := chunks.Finish()
	if err != nil || response == nil {
		return response, err
	}
	response.ID, response.Upstream = id, upstream
	// Prefer the served model header from routing proxies if present.
	response.Model = transport.Served(first.Header, first.StatusCode, response.Model, p.built.Refused().Spec.ServedHeaders)
	if response.Usage != nil {
		response.Usage.Tier = servedTier(asked, first.Header)
	}
	return response, nil
}

// source streams Gemini SSE events across continuation hops and resumes dropped connections.
type source struct {
	c        *client
	p        *prepared
	ctx      context.Context
	connect  time.Duration
	slots    *slots
	hops     int
	body     map[string]any
	response *http.Response
	events   *transport.Events
	finished []map[string]any
	resume   string
	sends    int
	done     bool
	// Synchronizes stream callbacks across hops.
	tell *told
}

func (s *source) close() {
	if s.response != nil {
		s.response.Body.Close()
	}
}

// open starts a streamGenerateContent HTTP request.
func (s *source) open() (*http.Response, error) {
	payload, address := s.body, s.c.base+"/models/"+s.p.model+":streamGenerateContent?alt=sse"
	if s.c.assist != nil {
		payload, address = enveloped(s.p.envelope, s.body), s.c.base+":streamGenerateContent?alt=sse"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to build Gemini request: %w", err)
	}
	call, err := http.NewRequestWithContext(s.ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	call.Header = s.p.header.Clone()
	if !s.c.plain() {
		call.Header.Set("Accept", "text/event-stream")
	}
	spec, hosted := s.p.built.Kinds()
	call = transport.Pin(call, s.p.built.Call(), spec, hosted)
	response, err := transport.Send(s.c.sender(s.p.built.Settings(), s.connect), call, data, true)
	if err != nil {
		return nil, transport.Timed(err, transport.PhaseConnect)
	}
	if err := s.tell.opened(response.Header); err != nil {
		response.Body.Close()
		return nil, &stopped{err}
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(response.Body, transport.ErrorBodyLimit))
		return nil, s.c.refusal(s.p, response.StatusCode, response.Header, body)
	}
	s.events = transport.NewEvents(response.Body)
	return response, nil
}

// next returns the next SSE event frame, opening continuation hops and retrying dropped streams.
func (s *source) next() (*transport.Frame, error) {
	for {
		if s.done {
			return nil, io.EOF
		}
		frame, err := s.events.Next()
		if err == nil {
			data := strings.TrimSpace(frame.Data)
			if data == "[DONE]" {
				err = io.EOF
			} else if data == "" {
				continue
			} else {
				var event map[string]any
				if json.Unmarshal([]byte(data), &event) != nil {
					log.Debug().Msg("Non-JSON Gemini SSE line: " + strs.Head(strings.ToValidUTF8(data, ""), 200))
					continue
				}
				transport.ExactFields(event, []byte(data), "args")
				transport.ExactFields(event, []byte(data), "partialArgs")
				if s.c.assist != nil {
					event = unwrapped(event)
				}
				done := len(s.finished)
				event, token := split(event, &s.finished)
				if token != "" && len(s.finished) > done && len(s.finished) >= s.hops {
					cand := candidate(event)
					capped := map[string]any{}
					for k, v := range cand {
						capped[k] = v
					}
					capped["finishReason"] = "MAX_TOKENS"
					event["candidates"] = []any{capped}
					event["usageMetadata"] = mergeUsage(s.finished)
					token = ""
				}
				if token != "" {
					s.resume, s.sends = token, 0
				} else if transport.Text(candidate(event)["finishReason"]) != "" {
					s.resume = ""
				}
				raw, _ := json.Marshal(event)
				return &transport.Frame{Data: string(raw), Fields: map[string]string{}}, nil
			}
		}
		if !errors.Is(err, io.EOF) {
			if stream, ok := errors.AsType[*transport.StreamError](err); ok {
				if stream.Header == nil && s.response != nil {
					stream.Header = s.response.Header
				}
				return nil, stream
			}
			if s.resume == "" || s.sends >= tokenSends {
				return nil, fmt.Errorf("Gemini request failed: %w", err)
			}
			log.Warn().Msgf("Gemini stream dropped (%s); resuming from continuation token", err)
		}
		if s.resume == "" || s.sends >= tokenSends {
			s.done = true
			return nil, io.EOF
		}
		s.close()
		s.body = withToken(s.p.request, s.resume)
		s.sends++
		response, err := s.open()
		if err != nil {
			return nil, err
		}
		s.response = response
	}
}

func withToken(request map[string]any, token string) map[string]any {
	out := map[string]any{}
	for k, v := range request {
		out[k] = v
	}
	out["continuationToken"] = token
	return out
}

// told serializes StreamEvent delivery and drops events after the attempt finishes.
type told struct {
	mu    sync.Mutex
	fn    provider.StreamFunc
	ended bool
}

// stream returns the wrapped event callback, or nil if no callback was provided.
func (t *told) stream() provider.StreamFunc {
	if t.fn == nil {
		return nil
	}
	return t.event
}

func (t *told) event(event provider.StreamEvent) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return nil
	}
	return t.fn(event)
}

// opened emits EventOpened with response headers.
func (t *told) opened(header http.Header) error {
	if t.fn == nil {
		return nil
	}
	return t.event(provider.StreamEvent{Kind: provider.EventOpened, Header: header})
}

func (t *told) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ended = true
}

// stopped wraps an error returned by the stream consumer.
type stopped struct{ err error }

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }
