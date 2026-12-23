package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Request byte threshold above which unreachable-endpoint errors may indicate payload rejection.
const largeRequest = 256 * 1024

// SentError records the target URL and payload size for a failed wire request.
type SentError struct {
	URL   string
	Bytes int
	Err   error
}

func (e *SentError) Error() string { return e.Err.Error() }

func (e *SentError) Unwrap() error { return e.Err }

// stalls tracks consecutive stream stall counts per session route key.
type stalls struct {
	mu       sync.Mutex
	sessions map[string]int
}

func (s *stalls) count(session string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[session]
}

func (s *stalls) bump(session string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[session]++
	return s.sessions[session]
}

func (s *stalls) clear(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, session)
}

// forget clears all stall streaks for session across every route.
func (s *stalls) forget(session string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.sessions {
		if strings.HasPrefix(key, session+"\x00") {
			delete(s.sessions, key)
		}
	}
}

// Rested clears consecutive stall streaks for session across all routes so subsequent requests are not circuit-broken.
func (r *Registry) Rested(session string) {
	if r.host == nil || r.host.stalls == nil || session == "" {
		return
	}
	r.host.stalls.forget(session)
}

// retried retries pre-delivery transient stream failures up to transports.stream_retries and trips a circuit breaker on repeated stalls.
type retried struct {
	client provider.Client
	config *config.Config
	stalls *stalls
}

func (r *retried) Route() provider.Route {
	return r.client.Route()
}

func (r *retried) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := r.config
	if request.Config != nil {
		cfg = request.Config
	}
	retries := cfg.GetInt(transportconfig.StreamRetries)
	giveup := cfg.GetInt(transportconfig.StaleGiveup)
	// Track stalls per session and route so fallbacks or other models start with a fresh streak; skip sessionless requests.
	route := r.client.Route()
	session := ""
	if request.SessionID != "" {
		session = request.SessionID + "\x00" + route.Provider + "\x00" + request.Model + "\x00" + route.BaseURL
	}
	for attempt := 0; ; attempt++ {
		if streak := r.stalls.count(session); session != "" && giveup > 0 && streak >= giveup {
			return nil, &provider.APIError{Provider: r.client.Route().Provider, Model: request.Model, Kind: provider.ErrNetwork,
				Reason: provider.ReasonTimeout, Hints: provider.Hints{Fallback: true},
				Message: fmt.Sprintf("The provider returned no response %s in a row, so icebath stopped retrying. Switch models or start a new "+
					"session and try again.", strs.Count(streak, "time")), Own: true}
		}
		delivered, tool := false, false
		started := time.Now()
		response, err := r.client.Stream(ctx, request, func(event provider.StreamEvent) error {
			delivered = delivered || event.Delivers()
			tool = tool || event.Kind == provider.EventToolStart
			if fn == nil {
				return nil
			}
			return fn(event)
		})
		if err == nil {
			r.stalls.clear(session)
			return response, nil
		}
		if _, stalled := errors.AsType[*StallError](err); stalled && session != "" {
			r.stalls.bump(session)
		} else if waited, ok := errors.AsType[*WaitedError](err); ok && waited.Waited > 0 && session != "" {
			log.Warn().Msgf("Interrupted provider wait counted as stale; consecutive stale attempts=%d", r.stalls.bump(session))
		}
		if ctx.Err() != nil {
			return nil, err
		}
		failure, ok := errors.AsType[*provider.APIError](err)
		transient := ok && failure.StatusCode == 0 && failure.Retryable() &&
			(failure.Kind == provider.ErrNetwork || failure.Kind == provider.ErrEmptyResponse)
		if delivered {
			if transient {
				log.Warn().Err(err).Msg("Streaming failed after partial delivery, not retrying")
			}
			return nil, err
		}
		if !transient {
			return nil, err
		}
		if attempt >= retries {
			r.exhausted(fn, failure, err, retries+1)
			return nil, err
		}
		r.dropped(fn, err, attempt+1, retries+1, tool, time.Since(started))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(math.Min(float64(time.Second)*math.Pow(2, float64(attempt)), float64(4*time.Second)))):
		}
	}
}

// dropped emits status and warning logs when retrying a stream that dropped before delivering output.
func (r *retried) dropped(fn provider.StreamFunc, err error, attempt, attempts int, tool bool, after time.Duration) {
	kind := "drop"
	if tool {
		kind = "drop mid tool-call"
		Say(fn, provider.EventStatus, "Connection dropped while the model was writing a tool call; reconnecting.")
	}
	route := r.client.Route()
	name := route.Provider
	name = cmp.Or(name, "provider")
	reason := dropReason(err)
	log.Warn().Bool("mid_tool_call", tool).Msgf("Stream %s on attempt %d/%d, retrying. provider=%s base_url=%s error=%s", kind, attempt,
		attempts, name, route.Shown(), strs.Head(err.Error(), 240))
	Say(fn, provider.EventStatus, fmt.Sprintf("Response from %s dropped after %s: %s. Reconnecting (attempt %d of %d).", name,
		strs.Span(max(after.Round(100*time.Millisecond), 100*time.Millisecond)), reason, attempt, attempts))
	Say(fn, provider.EventActivity, fmt.Sprintf("reconnecting (attempt %d of %d): %s", attempt, attempts, reason))
}

// dropReason returns a concise user-facing reason for a stream drop.
func dropReason(err error) string {
	switch {
	case Phase(err) != "":
		return "timed out"
	case unreached(err):
		return "connection lost"
	}
	return strs.Line(err.Error())
}

// exhausted emits a final status notice when all stream retries fail.
func (r *retried) exhausted(fn provider.StreamFunc, failure *provider.APIError, err error, attempts int) {
	tries := strs.Count(attempts, "try")
	if failure.Kind == provider.ErrEmptyResponse {
		times := strs.Count(attempts, "time")
		if attempts == 1 {
			times = "once"
		}
		Say(fn, provider.EventStatus, fmt.Sprintf("⚠ The provider returned empty responses %s and may be having trouble. Please try again in a "+
			"moment.", times))
		return
	}
	if cutoff, ok := errors.AsType[*LifetimeError](err); ok {
		Say(fn, provider.EventStatus, fmt.Sprintf("⚠ %s Occurred on all %s.", cutoff.Error(), tries))
		return
	}
	raw, size := r.client.Route().BaseURL, -1
	if sent, ok := errors.AsType[*SentError](err); ok {
		raw, size = cmp.Or(sent.URL, raw), sent.Bytes
	}
	host := "the provider"
	if u, perr := url.Parse(raw); perr == nil && u.Hostname() != "" {
		host = strings.ToLower(u.Hostname())
	}
	line := fmt.Sprintf("⚠ icebath received no response from %s in %s", host, tries)
	switch {
	case size < 0:
		line += ", and it appears unreachable. Please try again in a moment."
	case size >= largeRequest:
		line += fmt.Sprintf(". The request was %s, and the provider or an upstream proxy may reject requests that large.", strs.Size(float64(size)))
	default:
		line += fmt.Sprintf(", and it appears unreachable with a %s request. Please try again in a moment.", strs.Size(float64(size)))
	}
	Say(fn, provider.EventStatus, line)
}
