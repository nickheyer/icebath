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

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// pump bridges a streaming provider response through Relay and writes plugin-filtered chunks to the client pipe.
type pump struct {
	// Serializes stream reads and pipe writes. Never locked while mu is held.
	io sync.Mutex
	mu sync.Mutex
	// Upstream SSE or eventstream piece reader.
	pieces *transport.Pieces
	// Pieces sent to the bridge awaiting confirmation, oldest first.
	pending []piece
	// Set once plugins alter or synthesize chunks, preventing raw fallback.
	unmatched bool
	out       *io.PipeWriter
	// Timestamp when the bridge received a chunk and has not responded yet.
	held time.Time
	// Closed once the upstream request opens or fails.
	opened chan struct{}
	// Set once Relay stops processing the stream.
	gone bool
}

// piece pairs a canonical JSON representation with the raw upstream bytes.
type piece struct {
	canonical string
	raw       []byte
}

// streamed routes a streaming model request through Relay, falling back to a direct request before send if Relay fails.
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
			return fallback("plugins returned a response without sending the request")
		case <-timer.C:
			if f.abandon() {
				return fallback(gaveUp(fmt.Sprintf("plugins delayed the request for %v before sending", limit)))
			}
		case <-dead:
			dead = nil
			if f.abandon() {
				return fallback("runtime exited before sending the request")
			}
		case <-ctx.Done():
			f.abandon()
			ended()
			return nil, ctx.Err()
		}
	}
}

// settle waits briefly for the bridge RPC to finish after an early stream failure, then lands the flight.
func (h *Host) settle(answer chan error, answered bool, ended func()) {
	if !answered {
		select {
		case <-answer:
		case <-time.After(h.settings().GetDuration(nemorelayconfig.PluginTimeout)):
		}
	}
	ended()
}

// pumped monitors the streaming bridge call and falls back to raw upstream chunks if Relay fails before modifying output.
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
			why, answered = "runtime exited while streaming the reply", true
		case <-tick.C:
			p.mu.Lock()
			held := p.held
			p.mu.Unlock()
			if !held.IsZero() && time.Since(held) > limit {
				why, answered = gaveUp(fmt.Sprintf("plugins delayed a stream chunk for %v", limit)), true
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
	// Wait for any in-flight bridge read or write to finish.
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
		p.out.CloseWithError(fmt.Errorf("NeMo Relay failed after plugins modified the reply, so the stream cannot continue: %s.", why))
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

// opened sends the streaming model request for the bridge and initializes the piece reader.
func (f *flight) opened(asked bridge.ModelSend) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("This call is not a streaming model request.", nil)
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
		return nil, callbackFailure(fmt.Sprintf("Provider returned HTTP status %d.", response.StatusCode), map[string]any{
			"status": response.StatusCode})
	}
	pieces, err := transport.NewPieces(response, m.exchange.Route.Mode == provider.ModeAnthropicMessages)
	if err != nil {
		// Discard unreadable streams so chunk callbacks fail cleanly.
		response.Body.Close()
		m.response, m.failure = nil, err
		return nil, callbackFailure(err.Error(), map[string]any{"phase": "read"})
	}
	p.mu.Lock()
	p.pieces = pieces
	p.mu.Unlock()
	return map[string]any{"status": response.StatusCode}, nil
}

// following reads the next chunk from the upstream stream for the bridge, passing non-content frames directly to the client.
func (f *flight) following(ctx context.Context) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("This call is not a streaming model request.", nil)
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
		return nil, callbackFailure("icebath fell back without NeMo Relay for this reply.", map[string]any{"gone": true})
	case pieces == nil:
		return nil, callbackFailure("The streaming request has not been sent yet.", nil)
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

// yielded writes a plugin-approved chunk to the client pipe, reusing raw bytes when unchanged or encoding modified chunks.
func (f *flight) yielded(chunk json.RawMessage) (any, error) {
	m := f.model
	if m == nil || m.stream == nil {
		return nil, callbackFailure("This call is not a streaming model request.", nil)
	}
	p := m.stream
	p.io.Lock()
	defer p.io.Unlock()
	p.mu.Lock()
	if p.gone {
		p.mu.Unlock()
		return nil, callbackFailure("icebath fell back without NeMo Relay for this reply.", map[string]any{"gone": true})
	}
	p.held = time.Time{}
	if p.pieces == nil {
		// Plugins are synthesizing a stream without sending the upstream request.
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
