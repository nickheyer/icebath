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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	chatcompletions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/chatcompletions/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Requests one long decode token may be sent with before a network that keeps dropping ends in an error
const tokenSends = 3

// Guidance a refusal of Google's API is given, by what went wrong
const (
	freeTier = "\n\nYour Google API key is on the free tier, which allows only a few hundred requests a day. The " +
		"agent makes several requests for each message, so the free tier runs out within a few messages.\nTurn on billing for your Google " +
		"Cloud project and make a new key there: https://aistudio.google.com/apikey"
	standardKey = "\n\nGoogle refused this kind of API key, and you don't need to sign in instead. Since June 19, 2026, Google refuses older " +
		"Standard Google Cloud keys for Gemini, and since September 2026 none of them works.\nOpen https://aistudio.google.com/api-keys, " +
		"check the key's type, and make a new Gemini API key. " +
		"Put the new key in GEMINI_API_KEY or GOOGLE_API_KEY in your keys file, remove older copies of those variables from your system, and " +
		"restart icebath, because a key left in your shell hides the one in the keys file. Details: https://ai.google.dev/gemini-api/docs/api-key"
	expressOnStudio = "\n\nGoogle gives keys that start with AQ. for both Google AI Studio and Vertex AI express mode, and each takes only " +
		"its own, so a Vertex express key is always refused at generativelanguage.googleapis.com.\nIf this key came from Google Cloud or " +
		"Vertex express mode, set the provider's Base URL or GEMINI_BASE_URL to https://aiplatform.googleapis.com/v1beta1."
	studioOnExpress = "\n\nIf this key starting with AQ. came from Google AI Studio at https://aistudio.google.com/apikey, it works only " +
		"at generativelanguage.googleapis.com. Clear the provider's aiplatform Base URL to use that address."
	missingKey = "Gemini needs an API key, and none is set. Connect Google AI Studio in /providers, or set GOOGLE_API_KEY or GEMINI_API_KEY " +
		"in your keys file.\nGet a key at https://aistudio.google.com/app/apikey."
)

type registrant struct {
	builder   *chatcompletions.Builder
	providers *provider.Registry
	pool      transport.Pool
}

// Field a refusal of a strict tool schema that requires nothing is kept under in Facts.Refused. Remedy on: every object of the tools'
// strict schemas that requires nothing is sent with a stand-in property it requires, which the calls are given back without
const fieldStandIns = "tools.functionDeclarations.parameters.required"

// Fields of the chat completions body a request is translated from, which a provider's extra_body sets before the translation. Its other
// fields are fields of the generateContent body
var chatFields = []string{"service_tier", "tool_choice", "thinking_config", "thinkingConfig", "max_tokens", "max_completion_tokens",
	"max_output_tokens", "temperature", "top_p", "stop", "response_format"}

func Register(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) {
	registry.Register(&registrant{builder: chatcompletions.NewBuilder(registry, cfg, providers, m), providers: providers})
}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeGeminiNative: func(route provider.Route) (provider.Client, error) {
			if spec, assist := r.assisted(route); assist != nil {
				if strings.TrimSpace(route.APIKey) == "" {
					return nil, fmt.Errorf("%s needs a signed-in Google account, and none is connected. Sign in in /providers.",
						cmp.Or(spec.DisplayName, route.Provider))
				}
				return &client{r: r, route: route, base: provider.AssistBase(route.BaseURL), assist: assist}, nil
			}
			if route.Auth != provider.AuthGCPOAuth && strings.TrimSpace(route.APIKey) == "" {
				return nil, errors.New(missingKey)
			}
			return &client{r: r, route: route, base: provider.GeminiBase(route.BaseURL)}, nil
		},
	}
}

// Rebuild closes the connections the wire pools after a transient transport failure, so the route's next request dials anew. false when it
// held none
func (r *registrant) Rebuild(route provider.Route) bool {
	return r.pool.Reset()
}

// Kind of the route and how it speaks Google's Code Assist API, nil for a kind that speaks Google's own Gemini API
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
	// How the route's kind speaks Google's Code Assist API, nil for Google's own Gemini API
	assist *provider.Assist
}

func (c *client) Route() provider.Route {
	return c.route
}

// Request the chat completions body of the request is translated into, with what it is read with. A Code Assist request is also the
// envelope each of its sends carries, its request being the one sent then
type prepared struct {
	built    *chatcompletions.Built
	model    string
	request  map[string]any
	header   http.Header
	envelope map[string]any
	thoughts bool
	// The tools' schemas carry required stand-ins, which their calls are given back without
	placed bool
}

// Google service whose Gemini API the route's address serves, as the kind claiming the address names it, else the route's kind. Empty
// for an address of neither
func (p *prepared) service() string {
	spec, hosted := p.built.Kinds()
	return cmp.Or(hosted.GeminiService, spec.GeminiService)
}

// prepare translates the chat completions body built from what is known of the model into a generateContent request: known when it is
// built again after a refusal taught something, otherwise what the models host knows now.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
	return c.build(ctx, request, known, false)
}

// build shapes the request as prepare does. A request sent again at the usual tier passes usual, and then none of its fields asks for a
// tier, neither its own nor those the provider's settings add
func (c *client) build(ctx context.Context, request *provider.Request, known *transport.Model, usual bool) (*prepared, error) {
	built, err := c.r.builder.Build(ctx, c.route, request, known)
	if err != nil {
		return nil, err
	}
	body := built.Body()
	model, _ := body["model"].(string)
	model = provider.StripOwn(cmp.Or(model, request.Model), built.Refused().Spec.Names()...)
	// Code Assist takes the OpenAPI subset of Gemini's parameters field, as Antigravity's backend insists on
	jsonSchema := c.assist == nil && strings.HasSuffix(strings.ToLower(c.base), "/v1beta")
	thoughts := c.assist != nil && c.assist.Thinking != nil && c.assist.Thinking(built.Call())
	var schemas provider.Schemas
	if c.assist != nil && c.assist.Tools != nil {
		schemas = c.assist.Tools(built.Call())
	}
	// A strict schema that requires nothing was refused for the model, so its schemas carry the required stand-ins from then on
	if remedy, ok := built.Known().Facts.Remedy(fieldStandIns); ok && remedy.Kind == provider.RemedyOn && schemas.Strict {
		schemas.Placeholders = true
	}
	// The provider's extra_body fields, then its model's, go over the request as it was built and under the request's own fields: those of
	// a chat completions body before the request is translated, every other one into the generateContent body
	spec, hosted := built.Kinds()
	asked := c.asks(request.Extra, provider.ModeAt(c.route.BaseURL, spec, hosted) == provider.ModeGeminiNative)
	native := map[string]any{}
	chat, copied := body, false
	for key, value := range transport.ExtraBody(built.Settings(), cmp.Or(strings.TrimSpace(request.Model), c.route.Model)) {
		if !slices.Contains(chatFields, key) {
			native[key] = value
			continue
		}
		if _, own := asked[key]; own {
			continue
		}
		if !copied {
			chat, copied = maps.Clone(body), true
		}
		chat[key] = cloned(value)
	}
	facts := built.Known().Facts
	generate := generateBody(chat, facts, jsonSchema, thoughts, schemas)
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

// header returns the headers of the request: its content type, the answer it accepts and who sends it, as the API at the route's address
// takes them, the route's headers, those the kind and the request's fields set, those every request to the provider carries, and its
// credential
func (c *client) header(ctx context.Context, request *provider.Request, built *chatcompletions.Built) (http.Header, error) {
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

// Whether the route's requests go as its program's own client sends them, over HTTP/1.1 alone with no Accept header
func (c *client) plain() bool {
	return c.assist != nil && c.assist.Plain
}

// HTTP client of the route's requests, HTTP/1.1 alone for a plain one
func (c *client) sender(settings config.View, connect time.Duration) *http.Client {
	if c.plain() {
		return c.r.pool.Plain(settings, connect, false)
	}
	return c.r.pool.Client(settings, connect, false)
}

// Whether the credential is an OAuth token, as Vertex's and every Code Assist sign-in's are, rather than an API key
func (c *client) bearer() bool {
	return c.assist != nil || c.route.Auth == provider.AuthGCPOAuth || c.route.Auth == provider.AuthOAuth
}

// Error of a refused request with the guidance its cause has: the free tier spent, a Standard key, a key and surface crossed, and for Code
// Assist what its quota, its account checks and its own errors say
func (c *client) refusal(p *prepared, status int, header http.Header, data []byte) *provider.APIError {
	return c.refusalOf(p.built.Refused(), p.service(), status, header, data)
}

// refusalOf returns the error of a refused request as refusal does, read with the request's own classifier at the Google service the
// route's address serves
func (c *client) refusalOf(refused transport.Refused, service string, status int, header http.Header, data []byte) *provider.APIError {
	failure := refused.HTTP(status, data, header)
	if c.assist != nil {
		return assistRefusal(failure, status, data)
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

// Streams one request: one that asked for the flex tier, which Google's API never falls back from by itself, waits out a short wait its
// refusal asks or goes at the usual tier, its answer saying so in Refused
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
		// The tier is read from the body sent, which holds the fields that the provider's settings add as well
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

// Tier a streamed answer was served at: the one the x-gemini-service-tier header names, which says standard where priority's overflow went
// to the usual tier ("monitor the x-gemini-service-tier header ... to detect downgrades", aistudio.google.com/docs/priority-inference);
// otherwise the one asked, since the flex tier is never left for another by Google's side. Empty for the usual tier
func servedTier(asked string, header http.Header) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(header.Get("x-gemini-service-tier"))), asked)
}

// jsonWithTools reads a refusal of a JSON response format beside tools, which the request then leaves out while it carries tools.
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

// readers returns what reads a refusal for what only this wire knows: a JSON response format beside tools, and for a Code Assist route
// a strict tool schema that requires nothing
func (c *client) readers() []transport.Reader {
	if c.assist == nil {
		return []transport.Reader{jsonWithTools}
	}
	return []transport.Reader{jsonWithTools, emptySchema}
}

// emptySchema reads a refusal of a tool schema that requires nothing, as a backend that validates function calls gives one, which the
// request then sends with the required stand-ins. A request that declares no such schema, or a model that already learned it, learns
// nothing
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

// requiresNothing reports whether a tool the request declares has parameters that are, or hold, an object that requires nothing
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

// unrequired reports whether the schema is an object that requires nothing, or holds one in its properties, its items or its branches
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

// asks returns the fields the request asks for itself, as the chat completions body it is built as takes them: those nested in its
// extra_body, of which Google's own API, native when the route's kinds say its address is, takes only the thinking config and the output
// cap, then its other fields over them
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

// headersOf returns the headers the request's fields add, such as those a service tier is asked with: the extra_headers nested in its
// extra_body, then its own over them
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

// layer puts the provider's fields into the body: an object into the body's object key by key, a list after the entries of the body's
// list, any other value in place of the body's. A field own holds keeps what the body has, and stays out of a body without it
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

// joined returns the body's list with each of the provider's entries the list does not hold already after it
func joined(held, list []any) []any {
	out := slices.Clone(held)
	for _, entry := range list {
		if !slices.ContainsFunc(out, func(have any) bool { return reflect.DeepEqual(have, entry) }) {
			out = append(out, cloned(entry))
		}
	}
	return out
}

// cloned returns a copy of a value the settings hold, its objects and lists copied all the way down, so no request changes the settings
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

// One request of the stream, every tier field left out when it goes at the usual tier, with the body it sent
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
	// The provider's id of the answer, the first hop's, and who served it behind a router as the answer names it
	var id, upstream string
	handle := func(f *transport.Frame) (bool, bool, error) {
		var event map[string]any
		if json.Unmarshal([]byte(f.Data), &event) != nil {
			return false, false, nil
		}
		transport.ExactFields(event, []byte(f.Data), "args")
		id = cmp.Or(id, strings.TrimSpace(transport.Text(event["responseId"])))
		upstream = cmp.Or(transport.Upstream(event), upstream)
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
		return nil, chatcompletions.Unstopped(err)
	}
	response, err := chunks.Finish()
	if err != nil || response == nil {
		return response, err
	}
	response.ID, response.Upstream = id, upstream
	// The model a routing proxy's headers name as the one that served the answer, otherwise the one the answer names
	response.Model = transport.Served(first.Header, first.StatusCode, response.Model, p.built.Refused().Spec.ServedHeaders)
	if response.Usage != nil {
		response.Usage.Tier = servedTier(asked, first.Header)
	}
	return response, nil
}

// Events of every hop of one streamed turn, a dropped stream taken up again from the last token it gave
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
	// What tells the turn's consumer each answer that opens, whichever hop opens it
	tell *told
}

func (s *source) close() {
	if s.response != nil {
		s.response.Body.Close()
	}
}

// Opens one streamGenerateContent request of the body, inside the request's envelope at Code Assist's own method for a Code Assist route
func (s *source) open() (*http.Response, error) {
	payload, address := s.body, s.c.base+"/models/"+s.p.model+":streamGenerateContent?alt=sse"
	if s.c.assist != nil {
		payload, address = enveloped(s.p.envelope, s.body), s.c.base+":streamGenerateContent?alt=sse"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("The request to Gemini could not be built: %w", err)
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

// The next event of the turn as a frame, the long decode's next hop opened when one ends on a continuation token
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
			if s.resume == "" || s.sends >= tokenSends {
				return nil, fmt.Errorf("The request to Gemini failed: %w", err)
			}
			log.Warn().Msgf("Gemini stream dropped (%s); resuming from its last checkpoint", err)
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

// told passes the events of one attempt to its consumer one at a time, whichever goroutine of the attempt tells them, and none once the
// attempt ended
type told struct {
	mu    sync.Mutex
	fn    provider.StreamFunc
	ended bool
}

// stream returns the consumer as the attempt tells it its events, nil for none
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

// opened tells the consumer that an answer of the provider arrived, with its headers, before its status is judged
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

// Error the consumer returned when told an answer opened, which ends the request as it is
type stopped struct{ err error }

func (e *stopped) Error() string { return e.err.Error() }

func (e *stopped) Unwrap() error { return e.err }
