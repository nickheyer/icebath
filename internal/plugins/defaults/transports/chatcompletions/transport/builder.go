package transport

import (
	"cmp"
	"context"
	"errors"
	"net/http"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// Builder constructs chat completions requests and parses replies for protocols that translate to or from the chat completions shape (such as native Gemini).
type Builder struct {
	r *registrant
}

func NewBuilder(registry *transport.Registry, cfg *config.Config, providers *provider.Registry, m *models.Models) *Builder {
	return &Builder{r: newRegistrant(registry, cfg, providers, m)}
}

// Built represents a prepared request for a route.
type Built struct {
	c *client
	p *prepared
}

// Know returns the current model facts for the request's model and route.
func (b *Builder) Know(ctx context.Context, route provider.Route, request *provider.Request) *transport.Model {
	return transport.Know(ctx, b.r.models, cmp.Or(request.Config, b.r.config), route, request.Model)
}

// Build prepares the request using known model facts if provided, or reads current facts from the models registry.
func (b *Builder) Build(ctx context.Context, route provider.Route, request *provider.Request, known *transport.Model) (*Built, error) {
	c := &client{r: b.r, route: route}
	p, err := c.prepare(ctx, request, known)
	if err != nil {
		return nil, err
	}
	return &Built{c: c, p: p}, nil
}

// Body returns the request payload in chat completions format.
func (b *Built) Body() map[string]any { return b.p.body }

func (b *Built) Limits() transport.Limits { return b.p.limits }

func (b *Built) Refused() transport.Refused { return b.p.refused }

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

// Normalize converts a complete chat completion payload into a provider response.
func (b *Built) Normalize(payload map[string]any, header http.Header) (*provider.Response, error) {
	return b.c.normalize(b.p, payload, header)
}

// Chunks reassembles streamed chat completion chunks into a provider response and emits stream events.
type Chunks struct {
	s *stream
}

func (b *Built) Chunks(fn provider.StreamFunc, header http.Header, status int) *Chunks {
	return &Chunks{s: newStream(b.c, b.p, fn, &http.Response{Header: header, StatusCode: status})}
}

// Feed processes one chat completion chunk and reports whether streaming must stop.
func (c *Chunks) Feed(chunk map[string]any) (bool, error) {
	if err := c.s.emit(provider.EventActivity, "receiving reply"); err != nil {
		return true, Unstopped(err)
	}
	stop, err := c.s.chunk(chunk)
	return stop, Unstopped(err)
}

// Delivered reports whether any part of the reply was emitted to the stream consumer.
func (c *Chunks) Delivered() bool { return c.s.delivered }

// Finish finalizes the chunk stream and returns the assembled provider response.
func (c *Chunks) Finish() (*provider.Response, error) {
	response, err := c.s.finish()
	return response, Unstopped(err)
}

// Unstopped unwraps a consumer-abort wrapper error and returns any other error unchanged.
func Unstopped(err error) error {
	if stop, ok := errors.AsType[*stopped](err); ok {
		return stop.err
	}
	return err
}
