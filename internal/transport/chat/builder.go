package chat

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Message carrier key used to persist chat completions replay data.
const carrier = string(provider.ModeChatCompletions)

// Builder constructs chat completions requests and parses replies for chat completions and protocols translated to or from it.
type Builder struct {
	config      *config.Config
	providers   *provider.Registry
	models      *models.Models
	registry    *transport.Registry
	grammarless *sync.Map
}

// NewBuilder creates a shared chat completions request builder and reply normalizer.
func NewBuilder(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) *Builder {
	return &Builder{registry: registry, config: cfg, providers: providers, models: m, grammarless: &sync.Map{}}
}

// MarkGrammarless records that the endpoint base URL requires tool schemas without regex patterns or formats.
func (b *Builder) MarkGrammarless(base string) {
	b.grammarless.Store(strings.TrimRight(base, "/"), true)
}

// Know returns the current model facts for the request's model and route.
func (b *Builder) Know(ctx context.Context, route provider.Route, request *provider.Request) *transport.Model {
	return transport.Know(ctx, b.models, cmp.Or(request.Config, b.config), route, request.Model)
}

// Built represents a prepared chat completions request for a route.
type Built struct {
	b     *Builder
	route provider.Route
	p     *prepared
}

// Build prepares a chat completions request using known model facts if provided, or reads current facts from the models registry.
func (b *Builder) Build(ctx context.Context, route provider.Route, request *provider.Request, known *transport.Model) (*Built, error) {
	return b.BuildWith(ctx, route, request, known, false)
}

// BuildWith prepares a chat completions request, stripping service tier fields when usual is true.
func (b *Builder) BuildWith(ctx context.Context, route provider.Route, request *provider.Request, known *transport.Model, usual bool) (*Built, error) {
	p, err := b.build(ctx, route, request, known, usual)
	if err != nil {
		return nil, err
	}
	return &Built{b: b, route: route, p: p}, nil
}

// Shape initializes a Built handle with metadata and specs without constructing the full request payload.
func (b *Builder) Shape(ctx context.Context, route provider.Route, request *provider.Request, known *transport.Model) *Built {
	return &Built{b: b, route: route, p: b.shape(ctx, route, request, known)}
}

// Body returns the request payload in chat completions format.
func (b *Built) Body() map[string]any { return b.p.body }

// SetBody updates the request payload and its token estimate.
func (b *Built) SetBody(body map[string]any, tokens int) { b.p.body, b.p.tokens = body, tokens }

func (b *Built) URL() string { return b.p.url }

func (b *Built) SetURL(u string) { b.p.url = u }

func (b *Built) Header() http.Header { return b.p.header }

func (b *Built) SetHeader(h http.Header) { b.p.header = h }

func (b *Built) Limits() transport.Limits { return b.p.limits }

func (b *Built) SetLimits(l transport.Limits) { b.p.limits = l }

func (b *Built) Refused() transport.Refused { return b.p.refused }

func (b *Built) SetRefused(r transport.Refused) { b.p.refused = r }

func (b *Built) Tokens() int { return b.p.tokens }

// Known returns the mutable model facts updated by replies and refusals.
func (b *Built) Known() *transport.Model { return b.p.known }

// Facts returns the snapshot of model facts used when building the request.
func (b *Built) Facts() provider.Facts { return b.p.call.Facts }

// Settings returns the provider configuration view for this request.
func (b *Built) Settings() config.View { return b.p.settings }

// Ask returns the resolved reasoning request with provider defaults applied.
func (b *Built) Ask() provider.Ask { return b.p.call.Ask }

// Call returns the provider call context passed to provider hooks.
func (b *Built) Call() *provider.Call { return b.p.call }

// Kinds returns the route's provider spec and the hosted spec claiming its base URL.
func (b *Built) Kinds() (spec, hosted provider.Spec) { return b.p.spec, b.p.hosted }

func (b *Built) Request() *provider.Request { return b.p.request }

func (b *Built) Progress() bool { return b.p.progress }

func (b *Built) Templated() bool { return b.p.templated }

func (b *Built) NativeGemini() bool { return b.p.nativeGemini }

func (b *Built) Local() bool { return b.p.local }

func (b *Built) Hops() int { return b.p.hops }

// Uncached applies cache-bypass headers declared by the route and hosted specs to h.
func (b *Built) Uncached(h http.Header) { uncached(h, b.p) }

// Normalize converts a complete chat completion payload into a provider response.
func (b *Built) Normalize(payload map[string]any, header http.Header) (*provider.Response, error) {
	return b.b.reply(b.route, b.p, payload, header, http.StatusOK)
}

// Reply converts a chat completion payload with status into a provider response, rejecting empty choices.
func (b *Built) Reply(payload map[string]any, header http.Header, status int) (*provider.Response, error) {
	return b.b.reply(b.route, b.p, payload, header, status)
}

// Replied converts a chat completion payload into a provider response, allowing empty choices for bounded replay accounting.
func (b *Built) Replied(payload map[string]any, header http.Header, status int) (*provider.Response, error) {
	return b.b.replied(b.route, b.p, payload, header, status)
}

// Stream creates a chat-completions SSE stream assembler for this built request.
func (b *Built) Stream(fn provider.StreamFunc, header http.Header, status int, watch *transport.Watch, hear func(time.Duration)) *Stream {
	s := newStream(b.b, b.route, b.p, fn, &http.Response{Header: header, StatusCode: status})
	s.watch, s.hear = watch, hear
	return s
}

// Chunk carries one chat-completion chunk map and optional typed tool-call deltas for Chunks.Feed.
type Chunk struct {
	Body      map[string]any
	ToolCalls []ToolDelta
}

// Chunks reassembles streamed chat completion chunks into a provider response and emits stream events.
type Chunks struct {
	s *Stream
}

// Chunks initializes a chunk assembler for synthetic or translated chat-completion chunks.
func (b *Built) Chunks(fn provider.StreamFunc, header http.Header, status int) *Chunks {
	return &Chunks{s: newStream(b.b, b.route, b.p, fn, &http.Response{Header: header, StatusCode: status})}
}

// Feed processes one chat completion chunk and its typed tool-call deltas, reporting whether streaming must stop.
func (c *Chunks) Feed(chunk Chunk) (bool, error) {
	if err := c.s.emit(provider.EventActivity, "receiving reply"); err != nil {
		return true, Unstopped(err)
	}
	stop, err := c.s.chunk(chunk.Body, chunk.ToolCalls...)
	return stop, Unstopped(err)
}

// Delivered reports whether any part of the reply was emitted to the stream consumer.
func (c *Chunks) Delivered() bool { return c.s.delivered }

// Finish finalizes the chunk stream and returns the assembled provider response.
func (c *Chunks) Finish() (*provider.Response, error) {
	response, err := c.s.Finish()
	return response, Unstopped(err)
}

// Unstopped unwraps a consumer-abort wrapper error and returns any other error unchanged.
func Unstopped(err error) error {
	if stop, ok := errors.AsType[*stopped](err); ok {
		return stop.err
	}
	return err
}
