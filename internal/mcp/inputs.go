package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Maximum input rounds allowed per request before aborting.
const inputRounds = 16

// Retry interval while waiting on a pending URL elicitation.
const urlRetryEvery = 10 * time.Second

// URLElicitationError reports a request blocked on a browser step that was declined, canceled, or timed out.
type URLElicitationError struct {
	Server  string
	Method  string
	URLs    []string
	Outcome string
	Wait    time.Duration
}

// Error formats the server name, method, and redacted or excerpted URLs for the elicitation failure.
func (e *URLElicitationError) Error() string {
	links := shownLinks(e.URLs)
	switch e.Outcome {
	case "pending":
		return fmt.Sprintf("MCP server '%s' requires finishing the browser step at %s before %s can complete. The user accepted it, but the server has not reported completion within %ds. Retry once the user confirms completion.",
			e.Server, links, e.Method, int(e.Wait.Seconds()))
	case "cancel":
		return fmt.Sprintf("MCP server '%s' requires the browser step at %s before %s can complete; the user dismissed the prompt.", e.Server, links, e.Method)
	}
	return fmt.Sprintf("MCP server '%s' requires the browser step at %s before %s can complete; the user declined to open it.", e.Server, links, e.Method)
}

// shownLinks formats server-supplied URLs for display, redacting valid HTTP/HTTPS URLs and excerpting other values.
func shownLinks(links []string) string {
	shown := make([]string, len(links))
	for i, raw := range links {
		if link, ok := webLink(raw); ok {
			shown[i] = Redact(link)
		} else {
			shown[i] = excerpt(raw)
		}
	}
	return strings.Join(shown, ", ")
}

// modern reports the active protocol version if the session uses per-request revisions.
func (s *Session) modern() (string, bool) {
	v := s.ProtocolVersion()
	return v, v != "" && !handshakeVersion(v)
}

// stamp writes per-request protocol version, clientInfo, and clientCapabilities into params._meta.
func (s *Session) stamp(msg *Message, version string) error {
	params := map[string]json.RawMessage{}
	if len(msg.Params) > 0 && string(msg.Params) != "null" {
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return fmt.Errorf("failed to prepare request %s: %w", msg.Method, err)
		}
	}
	meta := map[string]json.RawMessage{}
	if raw, ok := params["_meta"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return fmt.Errorf("failed to prepare request %s: %w", msg.Method, err)
		}
	}
	for key, value := range map[string]any{
		"io.modelcontextprotocol/protocolVersion":    version,
		"io.modelcontextprotocol/clientInfo":         Implementation{Name: ClientName, Version: provider.Version()},
		"io.modelcontextprotocol/clientCapabilities": s.capabilities(),
	} {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		meta[key] = raw
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	params["_meta"] = raw
	msg.Params, err = json.Marshal(params)
	return err
}

// roundTrip sends one request with a fresh ID and registers any progress callback.
func (s *Session) roundTrip(ctx context.Context, method string, params map[string]any, progress ProgressFunc) (json.RawMessage, error) {
	id := nextID()
	body := maps.Clone(params)
	if body == nil {
		body = map[string]any{}
	}
	if progress != nil {
		body["_meta"] = map[string]any{"progressToken": id}
		key := IDKey(id)
		s.mu.Lock()
		s.progress[key] = func(p ProgressParams) { progress(p.Progress, p.Total, p.Message) }
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.progress, key)
			if queued := s.progressQueue[key]; len(queued) > 0 {
				s.progressQueued -= len(queued)
				delete(s.progressQueue, key)
				s.progressOrder = slices.DeleteFunc(s.progressOrder, func(k string) bool { return k == key })
			}
			for s.progressBusy == key {
				s.progressDone.Wait()
			}
			s.mu.Unlock()
		}()
	}
	raw, err := encodeParams(body)
	if err != nil {
		return nil, err
	}
	var result json.RawMessage
	if err := s.request(ctx, &Message{JSONRPC: "2.0", ID: id, Method: method, Params: raw}, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// callWithInputs executes a request and resolves any input_required or URL elicitation rounds until completion.
func (s *Session) callWithInputs(ctx context.Context, method string, params map[string]any, progress ProgressFunc, out any) error {
	accepted := map[string]bool{}
	var deadline time.Time
	for round := 0; ; round++ {
		raw, err := s.roundTrip(ctx, method, params, progress)
		if rpc, ok := errors.AsType[*RPCError](err); ok && rpc.Code == CodeURLElicitationRequired {
			if err := s.awaitURLs(ctx, method, rpc, accepted, &deadline); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		var head struct {
			ResultType string `json:"resultType"`
		}
		// An answer that cannot be read leaves unknown what the server did, so it fails as unanswered.
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &head); err != nil {
				return &UnansweredError{Err: fmt.Errorf("invalid response from server for %s: %w", method, err)}
			}
		}
		switch head.ResultType {
		case "", "complete":
			if out == nil || len(raw) == 0 {
				return nil
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return &UnansweredError{Err: fmt.Errorf("invalid response from server for %s: %w", method, err)}
			}
			return nil
		case "input_required":
		default:
			return &UnansweredError{Err: fmt.Errorf("MCP server %s returned unknown result type for %s: “%s”.", s.opts.Name, method,
				excerpt(head.ResultType))}
		}
		if round+1 >= inputRounds {
			return fmt.Errorf("MCP server %s exceeded %d input rounds for %s.", s.opts.Name, inputRounds, method)
		}
		if params, err = s.fulfill(ctx, method, raw, params); err != nil {
			return err
		}
	}
}

// fulfill resolves all entries in an input_required response and returns updated params for the next round.
func (s *Session) fulfill(ctx context.Context, method string, raw json.RawMessage, params map[string]any) (map[string]any, error) {
	var asked struct {
		Requests map[string]struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		} `json:"inputRequests"`
		State *string `json:"requestState"`
	}
	if err := json.Unmarshal(raw, &asked); err != nil {
		return nil, fmt.Errorf("invalid input request from server for %s: %w", method, err)
	}
	if len(asked.Requests) == 0 && asked.State == nil {
		return nil, fmt.Errorf("MCP server %s requested input for %s with no inputRequests or requestState.", s.opts.Name, method)
	}
	responses := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(asked.Requests)) {
		request := asked.Requests[key]
		answer, err := s.input(ctx, request.Method, request.Params)
		if err != nil {
			return nil, fmt.Errorf("MCP server %s requested invalid input %s for %s: %w", s.opts.Name, excerpt(key), method, err)
		}
		responses[key] = answer
	}
	next := map[string]any{}
	for k, v := range params {
		if k != "inputResponses" && k != "requestState" {
			next[k] = v
		}
	}
	if len(asked.Requests) > 0 {
		next["inputResponses"] = responses
	}
	if asked.State != nil {
		next["requestState"] = *asked.State
	}
	return next, nil
}

// input dispatches one server input request to the configured Elicitor or Sampler.
func (s *Session) input(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case MethodElicit:
		if s.opts.Elicitor == nil {
			return nil, errors.New("server requested elicitation/create but elicitation is disabled")
		}
		var p ElicitParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("decode elicitation/create params: %w", err)
		}
		result, failure := s.opts.Elicitor.Elicit(ctx, &p)
		if failure != nil {
			return nil, failure
		}
		return result, nil
	case MethodCreateMessage:
		if s.opts.Sampler == nil {
			return nil, errors.New("server requested sampling/createMessage but sampling is disabled")
		}
		var p CreateMessageParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("decode sampling/createMessage params: %w", err)
		}
		result, failure := s.opts.Sampler.CreateMessage(ctx, &p)
		if failure != nil {
			return nil, failure
		}
		return result, nil
	}
	return nil, fmt.Errorf("server requested unsupported input method %s", excerpt(method))
}

// awaitURLs prompts the user for each new URL elicitation and waits until the server reports completion or the retry interval elapses.
func (s *Session) awaitURLs(ctx context.Context, method string, rpc *RPCError, accepted map[string]bool, deadline *time.Time) error {
	var data struct {
		Elicitations []ElicitParams `json:"elicitations"`
	}
	if len(rpc.Data) == 0 || json.Unmarshal(rpc.Data, &data) != nil || len(data.Elicitations) == 0 {
		return rpc
	}
	tracker, ok := s.opts.Elicitor.(URLTracker)
	if !ok {
		return fmt.Errorf("MCP server %s requires a browser step, but elicitation is disabled: %w", s.opts.Name, rpc)
	}
	var waits []<-chan struct{}
	var links []string
	for i := range data.Elicitations {
		e := &data.Elicitations[i]
		links = append(links, e.URL)
		if e.Mode != "url" || e.ElicitationID == "" {
			return fmt.Errorf("MCP server %s sent an invalid URL elicitation request: %w", s.opts.Name, rpc)
		}
		if accepted[e.ElicitationID] && tracker.Done(e.ElicitationID) == nil {
			accepted[e.ElicitationID] = false
		}
		if !accepted[e.ElicitationID] {
			result, failure := s.opts.Elicitor.Elicit(ctx, e)
			if failure != nil {
				return failure
			}
			if result.Action != "accept" {
				return &URLElicitationError{Server: s.opts.Name, Method: method, URLs: []string{e.URL}, Outcome: result.Action}
			}
			accepted[e.ElicitationID] = true
		}
		if done := tracker.Done(e.ElicitationID); done != nil {
			waits = append(waits, done)
		}
	}
	wait := tracker.Wait()
	if deadline.IsZero() {
		*deadline = time.Now().Add(wait)
	}
	finished := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for _, done := range waits {
			select {
			case <-done:
			case <-stop:
				return
			}
		}
		close(finished)
	}()
	timer := time.NewTimer(urlRetryEvery)
	defer timer.Stop()
	select {
	case <-finished:
		return nil
	case <-timer.C:
		if time.Now().After(*deadline) {
			return &URLElicitationError{Server: s.opts.Name, Method: method, URLs: links, Outcome: "pending", Wait: wait}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
