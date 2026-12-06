package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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
	// The tools' schemas carry placeholders, which their calls are given back without
	placed bool
}

// prepare translates the chat completions body built from what is known of the model into a generateContent request: known when it is
// built again after a refusal taught something, otherwise what the models host knows now.
func (c *client) prepare(ctx context.Context, request *provider.Request, known *transport.Model) (*prepared, error) {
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
	generate := built.Known().Facts.ApplyRefused(generateBody(body, built.Known().Facts, jsonSchema, thoughts, schemas))
	p := &prepared{built: built, model: model, request: generate, thoughts: thoughts, placed: schemas.Placeholders}
	if c.assist != nil {
		p.envelope = c.wrap(built.Call(), model, generate)
	}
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
	if err := transport.Extra(h, request.Config, built.Refused().Spec, c.route, built.Settings(), transport.Affinity(ctx, request), false); err != nil {
		return nil, err
	}
	if c.bearer() {
		h.Set("Authorization", "Bearer "+strings.TrimSpace(c.route.APIKey))
	} else {
		h.Set("x-goog-api-key", strings.TrimSpace(c.route.APIKey))
	}
	p.header = h
	return p, nil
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
	failure := p.built.Refused().HTTP(status, data, header)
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
			base := strings.ToLower(c.base)
			if strings.Contains(base, "aiplatform.googleapis.com") {
				text += studioOnExpress
			} else if strings.Contains(base, "generativelanguage.googleapis.com") && strings.HasPrefix(strings.ToUpper(key), "AQ.") {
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
		response, err := transport.Resend(ctx, known, fn, func(fn provider.StreamFunc) (*provider.Response, map[string]any, error) {
			return c.attempt(ctx, asked, known, fn)
		}, jsonWithTools)
		if err == nil && response != nil && slower.Refused() {
			response.Refused = "flex"
		}
		if err == nil || ctx.Err() != nil {
			return response, err
		}
		again, stopped := slower.Again(ctx, err, asked, "Google's Gemini API", known, fn)
		if stopped != nil {
			return nil, stopped
		}
		if again == nil {
			return nil, err
		}
		asked = again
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

// One request of the stream, with the body it sent
func (c *client) attempt(ctx context.Context, request *provider.Request, known *transport.Model, fn provider.StreamFunc) (*provider.Response,
	map[string]any, error) {
	p, err := c.prepare(ctx, request, known)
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
	watch := &transport.Watch{Timeouts: timeouts, Model: p.model, Tokens: p.built.Tokens(), Emit: fn, Known: p.built.Known()}
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	src := &source{c: c, p: p, ctx: attempt, connect: timeouts.Connect, slots: newSlots(), hops: maxHops(p.request), body: p.request}
	src.slots.thoughts = p.thoughts
	if p.placed {
		src.slots.placed = placeholders(p.request)
	}
	if c.assist != nil {
		src.hops = assistLegs
	}
	stop := watch.Headers(cancel)
	first, err := src.open()
	stop()
	if err != nil {
		if failure, ok := errors.AsType[*provider.APIError](err); ok {
			return nil, failure
		}
		return nil, p.built.Refused().Transport(ctx, watch.Failed(ctx, err))
	}
	src.response = first
	defer func() { src.close() }()
	chunks := p.built.Chunks(fn, first.Header, first.StatusCode)
	handle := func(f *transport.Frame) (bool, bool, error) {
		var event map[string]any
		if json.Unmarshal([]byte(f.Data), &event) != nil {
			return false, false, nil
		}
		for _, piece := range translate(event, p.model, src.slots) {
			stop, err := chunks.Feed(piece)
			if err != nil || stop {
				return true, true, err
			}
		}
		return true, false, nil
	}
	if err := watch.Run(ctx, src.next, handle); err != nil {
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
	if err == nil && response != nil && response.Usage != nil {
		response.Usage.Tier = servedTier(asked, first.Header)
	}
	return response, err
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
	response, err := transport.Send(s.c.sender(s.p.built.Settings(), s.connect), call, data, true)
	if err != nil {
		return nil, transport.Timed(err, transport.PhaseConnect)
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
