package runtimes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// A streamed model request through Relay: the provider's events read for the bridge one at a time, and what Relay's plugins leave of each
// written to the body the client reads, the provider's own bytes where a piece is as the provider sent it
type pump struct {
	// One reader of the provider's pieces and one writer of the body at a time, held across that reading and writing, which mu never is
	io sync.Mutex
	mu sync.Mutex
	// The provider's answer read piece by piece, as the transport host reads a stream of any wire
	pieces *transport.Pieces
	// Pieces handed to the bridge that did not come back yet, oldest first
	pending []piece
	// A piece the plugins made or changed went out, so the provider's own pieces can no longer follow
	unmatched bool
	out       *io.PipeWriter
	// When a piece went to the bridge and nothing came of it since, zero while the bridge asks
	held time.Time
	// Closed once the request was sent and its answer began, or failed
	opened chan struct{}
	// The bridge's part is over: what it asks is refused
	gone bool
}

// One piece of the provider's stream as the bridge was handed it and as the provider wrote it
type piece struct {
	canonical string
	raw       []byte
}

// Runs a streamed model request through Relay: what the client reads once the provider began to answer, the provider's own answer for one
// it refused, and the request sent as it is when Relay can't take it before it went out
func (h *Host) streamed(ctx context.Context, f *flight, m *exchange, child *bridge.Child, params bridge.ModelExecute,
	direct func() (*http.Response, error)) (*http.Response, error) {
	reader, writer := io.Pipe()
	p := &pump{out: writer, opened: make(chan struct{})}
	m.stream = p
	var out bridge.ModelExecuted
	answer := make(chan error, 1)
	asking, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() { answer <- child.Call(asking, bridge.MethodModelStream, params, &out) }()
	ended := func() {
		cancel()
		h.land(f)
	}
	limit := h.settings().GetDuration(nemorelayconfig.PluginTimeout)
	timer := time.NewTimer(limit)
	defer timer.Stop()
	fallback := func(why gaveUp) (*http.Response, error) {
		ended()
		h.fellBack(params.Session, "model", why)
		return direct()
	}
	var early error
	answered := false
	dead := child.Done()
	for {
		select {
		case <-p.opened:
			if m.response == nil {
				go h.settle(answer, answered, ended)
				return nil, m.failure
			}
			if m.response.StatusCode < 200 || m.response.StatusCode >= 300 {
				go h.settle(answer, answered, ended)
				return m.response, nil
			}
			response := *m.response
			response.Header = m.response.Header.Clone()
			response.Header.Del("Content-Length")
			response.Header.Del("Content-Encoding")
			response.ContentLength, response.Uncompressed, response.Body = -1, true, reader
			go h.pumped(ctx, f, m, child, answer, answered, early, &out, ended)
			return &response, nil
		case err := <-answer:
			if f.begun() {
				answered, early = true, err
				continue
			}
			f.abandon()
			switch {
			case err == nil && out.Refused:
				ended()
				h.refused("model", out.Message)
				return nil, refusal(out.Message)
			case err != nil && ctx.Err() != nil:
				ended()
				return nil, ctx.Err()
			case err != nil:
				return fallback(gaveUp(strings.TrimSuffix(err.Error(), ".")))
			}
			return fallback("the plugins answered without sending it")
		case <-timer.C:
			if f.abandon() {
				return fallback(gaveUp(fmt.Sprintf("the plugins held it for %v before it went out", limit)))
			}
		case <-dead:
			dead = nil
			if f.abandon() {
				return fallback("the runtime ended before it went out")
			}
		case <-ctx.Done():
			f.abandon()
			ended()
			return nil, ctx.Err()
		}
	}
}

// Waits for the bridge's answer to a request whose stream never began, then lets the flight go
func (h *Host) settle(answer chan error, answered bool, ended func()) {
	if !answered {
		select {
		case <-answer:
		case <-time.After(h.settings().GetDuration(nemorelayconfig.PluginTimeout)):
		}
	}
	ended()
}

// Follows the stream to its end: as Relay left it, failed as the provider failed it, or, when Relay failed or icebath went on without it,
// the provider's own pieces from where the plugins left them, unless a piece the plugins changed went out already
func (h *Host) pumped(ctx context.Context, f *flight, m *exchange, child *bridge.Child, answer chan error, answered bool, early error,
	out *bridge.ModelExecuted, ended func()) {
	defer ended()
	p := m.stream
	defer m.response.Body.Close()
	limit := h.settings().GetDuration(nemorelayconfig.PluginTimeout)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	err := early
	var why gaveUp
	for !answered {
		select {
		case err = <-answer:
			answered = true
		case <-child.Done():
			why, answered = "the runtime ended while the reply streamed", true
		case <-tick.C:
			p.mu.Lock()
			held := p.held
			p.mu.Unlock()
			if !held.IsZero() && time.Since(held) > limit {
				why, answered = gaveUp(fmt.Sprintf("the plugins held a piece of the reply for %v", limit)), true
			}
		case <-ctx.Done():
			p.mu.Lock()
			p.gone = true
			p.mu.Unlock()
			p.out.CloseWithError(ctx.Err())
			return
		}
	}
	p.mu.Lock()
	p.gone = true
	p.mu.Unlock()
	// A read or write of the bridge's under way ends first
	p.io.Lock()
	defer p.io.Unlock()
	p.mu.Lock()
	pending, unmatched, failure := p.pending, p.unmatched, m.failure
	p.pending = nil
	p.mu.Unlock()
	switch {
	case why == "" && err == nil && out.Post == "":
		if tail := p.pieces.Tail(); len(tail) > 0 {
			p.out.Write(tail)
		}
		p.out.Close()
		return
	case why == "" && err != nil && callbacked(err):
		p.out.CloseWithError(cmp.Or(failure, err))
		return
	case why == "" && err != nil && ctx.Err() != nil:
		p.out.CloseWithError(ctx.Err())
		return
	case why == "" && err != nil:
		why = gaveUp(strings.TrimSuffix(err.Error(), "."))
	case why == "":
		why = gaveUp(out.Post)
	}
	h.fellBack(m.session, "stream", why)
	if unmatched {
		p.out.CloseWithError(fmt.Errorf("NeMo Relay failed after its plugins changed part of the reply, so the rest of it can't follow: %s.", why))
		return
	}
	for _, kept := range pending {
		if _, err := p.out.Write(kept.raw); err != nil {
			return
		}
	}
	for {
		raw, _, err := p.pieces.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				p.out.CloseWithError(err)
				return
			}
			break
		}
		if _, err := p.out.Write(raw); err != nil {
			return
		}
	}
	if tail := p.pieces.Tail(); len(tail) > 0 {
		p.out.Write(tail)
	}
	p.out.Close()
}

// Sends the streamed request as Relay's plugins leave it, under the call's own context, and opens its answer for the bridge to read
func (f *flight) opened(asked bridge.ModelSend) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("The call is no streamed model request.", nil)
	}
	p := m.stream
	if refused := f.begin(); refused != nil {
		return nil, refused
	}
	defer close(p.opened)
	defer f.finish()
	call, body, err := m.outgoing(f.ctx, asked)
	if err != nil {
		m.failure = err
		return nil, callbackFailure(err.Error(), nil)
	}
	response, err := m.send(f.ctx, call, body)
	if err != nil {
		m.failure = err
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "send"})
	}
	m.response = response
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, callbackFailure(fmt.Sprintf("The provider answered with HTTP status %d.", response.StatusCode), map[string]any{
			"status": response.StatusCode})
	}
	pieces, err := transport.NewPieces(response, m.exchange.Route.Mode == provider.ModeAnthropicMessages)
	if err != nil {
		// An answer whose stream can't be read is none, so nothing reads pieces of it
		response.Body.Close()
		m.response, m.failure = nil, err
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "read"})
	}
	p.mu.Lock()
	p.pieces = pieces
	p.mu.Unlock()
	return map[string]any{"status": response.StatusCode}, nil
}

// The next piece of the provider's stream for the bridge: what carries none, such as a keepalive or an error frame, goes straight to the
// client. The end of the stream said as done
func (f *flight) following(ctx context.Context) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("The call is no streamed model request.", nil)
	}
	p := m.stream
	p.io.Lock()
	defer p.io.Unlock()
	p.mu.Lock()
	gone, pieces := p.gone, p.pieces
	p.held = time.Time{}
	p.mu.Unlock()
	switch {
	case gone:
		return nil, callbackFailure("icebath went on without NeMo Relay for this reply.", map[string]any{"gone": true})
	case pieces == nil:
		return nil, callbackFailure("The streamed request was not sent, so it has no reply to read.", nil)
	}
	for {
		raw, chunk, err := pieces.Next()
		switch {
		case errors.Is(err, io.EOF):
			return map[string]any{"done": true}, nil
		case err != nil:
			p.mu.Lock()
			m.failure = err
			p.mu.Unlock()
			return nil, callbackFailure(err.Error(), map[string]any{"phase": "read"})
		case chunk == nil:
			if _, err := p.out.Write(raw); err != nil {
				return nil, callbackFailure(err.Error(), map[string]any{"phase": "write"})
			}
			continue
		}
		p.mu.Lock()
		p.pending = append(p.pending, piece{canonical: transport.Canonical(chunk), raw: raw})
		p.held = time.Now()
		p.mu.Unlock()
		return map[string]any{"chunk": chunk}, nil
	}
}

// Writes a piece of the reply as Relay's plugins leave it: the provider's own bytes when it is one the provider sent, those before it that
// did not come back dropped, otherwise the piece written again
func (f *flight) yielded(chunk json.RawMessage) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("The call is no streamed model request.", nil)
	}
	p := m.stream
	p.io.Lock()
	defer p.io.Unlock()
	p.mu.Lock()
	if p.gone {
		p.mu.Unlock()
		return nil, callbackFailure("icebath went on without NeMo Relay for this reply.", map[string]any{"gone": true})
	}
	p.held = time.Time{}
	if p.pieces == nil {
		// Nothing was sent: the plugins answer in the provider's place with pieces of their own, which the client reads from now on
		if refused := f.begin(); refused != nil {
			p.mu.Unlock()
			return nil, refused
		}
		response := m.inPlace(nil, true)
		pieces, err := transport.NewPieces(response, m.exchange.Route.Mode == provider.ModeAnthropicMessages)
		if err != nil {
			m.failure = err
			p.mu.Unlock()
			f.finish()
			close(p.opened)
			return nil, callbackFailure(err.Error(), nil)
		}
		m.response, p.pieces, p.unmatched = response, pieces, true
		f.finish()
		close(p.opened)
	}
	written, matched := []byte(nil), false
	wanted := transport.Canonical(chunk)
	for i, kept := range p.pending {
		if kept.canonical == wanted {
			p.pending, written, matched = p.pending[i+1:], kept.raw, true
			break
		}
	}
	if !matched {
		p.unmatched, written = true, p.pieces.Encode(chunk)
	}
	p.mu.Unlock()
	if _, err := p.out.Write(written); err != nil {
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "write"})
	}
	return map[string]any{}, nil
}
