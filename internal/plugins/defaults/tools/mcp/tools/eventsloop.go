package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// wakers tracks active subscription refresh loop wake channels keyed by (profile, server).
type wakers struct {
	mu   sync.Mutex
	held map[[2]string]map[chan struct{}]bool
}

// wake signals any active refresh loops for the given profile and server.
func (m *Servers) wake(profile, server string) {
	m.wakers.mu.Lock()
	defer m.wakers.mu.Unlock()
	for wake := range m.wakers.held[[2]string{profile, server}] {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// warnEvents logs a server event subscription warning.
func (p *pool) warnEvents(server, what string, err error) {
	p.m.logEvents(server, what, err)
}

// logEvents logs an event subscription error with credentials redacted.
func (m *Servers) logEvents(server, what string, err error) {
	log.Warn().Str("server", server).Str("error", mcp.Redact(err.Error())).Msg("MCP events: " + what)
}

// refreshing starts the background subscription renewal loop for an opt-in server session and returns a stop function.
func (p *pool) refreshing(ctx context.Context, srv *server, session *mcp.Session) func() {
	if srv.probe || p.loan != nil || !srv.currentSpec().Events {
		return func() {}
	}
	loopCtx, cancel := context.WithCancel(ctx)
	wake := make(chan struct{}, 1)
	key := [2]string{p.profile, srv.name}
	p.m.wakers.mu.Lock()
	if p.m.wakers.held[key] == nil {
		p.m.wakers.held[key] = map[chan struct{}]bool{}
	}
	p.m.wakers.held[key][wake] = true
	p.m.wakers.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			p.m.wakers.mu.Lock()
			delete(p.m.wakers.held[key], wake)
			if len(p.m.wakers.held[key]) == 0 {
				delete(p.m.wakers.held, key)
			}
			p.m.wakers.mu.Unlock()
		}()
		force := true
		for {
			select {
			case <-wake:
			default:
			}
			next := p.refresh(loopCtx, srv, session, force)
			if loopCtx.Err() != nil {
				return
			}
			force = false
			delay := min(events.MaxWait, max(events.MinWait, time.Until(next)))
			timer := time.NewTimer(delay)
			select {
			case <-loopCtx.Done():
				timer.Stop()
				return
			case <-wake:
			case <-timer.C:
			}
			timer.Stop()
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// refresh renews due (or all, when forced) subscriptions for srv and returns the next renewal deadline.
func (p *pool) refresh(ctx context.Context, srv *server, session *mcp.Session, force bool) time.Time {
	router, err := p.m.router()
	if err != nil {
		return time.Now().Add(events.MaxWait)
	}
	next := events.Never()
	for _, sub := range p.m.Subscriptions(p.cfg).Of(srv.name) {
		if ctx.Err() != nil {
			return next
		}
		due := sub.Due()
		if sub.Paused != "" || !force && due.After(time.Now()) {
			if sub.Paused == "" {
				next = earlier(next, due)
			}
			continue
		}
		next = earlier(next, p.renew(ctx, srv, session, router, sub.Route))
	}
	return next
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// renew refreshes a single subscription under the server lock, releasing deleted routes and removing terminal refusals.
func (p *pool) renew(ctx context.Context, srv *server, session *mcp.Session, router runner.Router, route string) time.Time {
	if err := srv.lock(ctx); err != nil {
		return time.Now().Add(events.MinWait)
	}
	defer srv.unlock()
	sub := p.m.Subscriptions(p.cfg).Subscriptions[route]
	if sub == nil || sub.Paused != "" {
		return events.Never()
	}
	kept := keptRoute(router, p.cfg, route)
	switch {
	case kept == nil:
		p.releaseAt(ctx, srv, session, sub, sub.URL)
		if err := p.m.forget(ctx, p.cfg, route); err != nil {
			p.warnEvents(srv.name, "failed to remove subscription "+route+" after webhook removal", err)
		}
		return events.Never()
	case kept.Disabled:
		return events.Never()
	}
	now := time.Now()
	address, unreachable := router.Address(p.cfg, route)
	if unreachable != "" {
		return p.failedRefresh(ctx, srv.name, route, errors.New(unreachable), now)
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout(srv.currentSpec()))
	defer cancel()
	result, err := session.EventCall(callCtx, mcp.MethodEventsSubscribe, events.Params(sub, address, kept.Secret))
	if err != nil {
		if failed, ok := errors.AsType[*mcp.RPCError](err); ok && events.Terminal(failed.Code) {
			p.warnEvents(srv.name, "subscription "+route+" rejected by server, removing", err)
			p.m.tell(p.cfg, sub, fmt.Sprintf("MCP server '%s' rejected the subscription to '%s' (%s), so it ended. Subscribe again to keep "+
				"receiving these events.", sub.Server, sub.Event, mcp.Redact(strs.Line(failed.Message))))
			if err := p.m.forget(ctx, p.cfg, route); err != nil {
				p.warnEvents(srv.name, "failed to remove rejected subscription "+route, err)
			}
			return events.Never()
		}
		if ctx.Err() != nil {
			return now.Add(events.MinWait)
		}
		return p.failedRefresh(ctx, srv.name, route, err, now)
	}
	var due time.Time
	stored := false
	if err := p.m.changeEvents(ctx, p.cfg, func(state *events.State) error {
		if held := state.Subscriptions[route]; held != nil && keptRoute(router, p.cfg, route) != nil {
			held.Take(events.Answered(result), address, now)
			due, stored = held.Due(), true
		}
		return nil
	}); err != nil {
		return p.failedRefresh(ctx, srv.name, route, err, now)
	}
	if !stored {
		p.releaseAt(ctx, srv, session, sub, address)
		return events.Never()
	}
	return due
}

// failedRefresh records a redacted single-line failure for the subscription, applies backoff, and returns the next retry time.
func (p *pool) failedRefresh(ctx context.Context, server, route string, err error, now time.Time) time.Time {
	retry := now.Add(events.MinWait)
	tries := 0
	var wait time.Duration
	if cerr := p.m.changeEvents(ctx, p.cfg, func(state *events.State) error {
		if held := state.Subscriptions[route]; held != nil {
			wait = held.Failed(mcp.Redact(strs.Line(err.Error())), now)
			retry, tries = held.Retry, held.Tries
		}
		return nil
	}); cerr != nil {
		p.warnEvents(server, "failed to save refresh error for "+route, cerr)
	}
	p.warnEvents(server, fmt.Sprintf("refreshing event subscription %s failed (attempt %d, next in %s)", route, tries, strs.Span(wait)), err)
	return retry
}

// releaseAt sends events/unsubscribe for a subscription after its webhook route was removed.
func (p *pool) releaseAt(ctx context.Context, srv *server, session *mcp.Session, sub *events.Subscription, address string) {
	if address == "" {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout(srv.currentSpec()))
	defer cancel()
	if _, err := session.EventCall(callCtx, mcp.MethodEventsUnsubscribe, events.Release(sub, address)); err != nil {
		if failed, ok := errors.AsType[*mcp.RPCError](err); !ok || failed.Code != events.CodeNotFound {
			p.warnEvents(srv.name, "failed to release subscription "+sub.Route+" after route removal", err)
		}
	}
}

// tell logs a subscription notice and dispatches it to the subscription's delivery target if non-local.
func (m *Servers) tell(cfg *config.Config, sub *events.Subscription, words string) {
	log.Info().Str("server", sub.Server).Str("event", sub.Event).Msg(words)
	if m.helpers.Runner == nil || sub.Deliver == "" || sub.Deliver == runner.Local {
		return
	}
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: sub.Route, Title: "MCP event " + sub.Event, Text: words,
		Display: words, Unattended: true, Deliver: sub.Deliver, Failure: sub.Deliver,
		Prepare: func(context.Context, *runner.Run) (string, *runner.Reply, error) {
			return "", &runner.Reply{Text: words}, nil
		}}
	if _, err := m.helpers.Runner.Dispatch(m.helpers.Runner.Context(), request, nil); err != nil {
		m.logEvents(sub.Server, "failed to deliver notice for subscription "+sub.Route, err)
	}
}

// Subscribing handles incoming MCP event webhook payloads and run completion callbacks.
type Subscribing struct {
	m *Servers
}

// Subscribing returns the runner registrant for MCP event subscriptions.
func (m *Servers) Subscribing() *Subscribing {
	return &Subscribing{m: m}
}

func (s *Subscribing) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "MCP events"}}
}

func (s *Subscribing) Owns() string { return Owner }

// Take processes an incoming webhook payload for an event subscription route (verification, termination, gap, or event occurrence).
func (s *Subscribing) Take(ctx context.Context, cfg *config.Config, route runner.Route, payload any) runner.Taken {
	body, ok := payload.(map[string]any)
	if !ok {
		return runner.Taken{Code: 400, Answer: map[string]any{"error": "The event payload must be a JSON object."}, Display: "Rejected non-object event payload."}
	}
	m := s.m
	sub := m.Subscriptions(cfg).Subscriptions[route.Name]
	kind, named := events.Kind(body)
	switch kind {
	case events.Verification:
		challenge, ok := events.Challenge(body)
		if !ok {
			return runner.Taken{Code: 400, Answer: map[string]any{"error": "Invalid verification challenge"},
				Display: "Rejected route check with missing or oversized challenge."}
		}
		log.Info().Str("route", route.Name).Msg("MCP event route answered verification challenge")
		return runner.Taken{Code: 200, Answer: map[string]any{"challenge": challenge}, Display: "Answered route verification challenge."}
	case events.Terminated:
		// Redact and collapse the server-provided termination reason to one line.
		reason := mcp.Redact(strs.Line(events.Ending(body)))
		taken := runner.Taken{Code: 200, Answer: map[string]any{"status": "terminated"}, Ended: true, Display: "Server ended subscription: " +
			reason}
		if sub != nil {
			taken.Tell = fmt.Sprintf("MCP server '%s' ended the subscription to '%s': %s. Subscribe again to keep receiving these events.", sub.Server,
				sub.Event, reason)
			log.Warn().Str("server", sub.Server).Str("route", route.Name).Str("event", sub.Event).Msg("MCP server ended event subscription: " + reason)
		}
		if err := m.changeEvents(ctx, cfg, func(state *events.State) error {
			delete(state.Subscriptions, route.Name)
			return nil
		}); err != nil {
			m.logEvents(route.Name, "failed to remove terminated subscription", err)
		}
		return taken
	case events.Gap:
		if cursor := events.CursorOf(body); cursor != "" {
			m.arrived(ctx, cfg, route.Name, map[string]any{"cursor": cursor}, false)
		}
		log.Warn().Str("route", route.Name).Msg("MCP event route: server reported an event gap, resuming from new cursor")
		return runner.Taken{Code: 200, Answer: map[string]any{"status": "gap"}, Display: "Server skipped events and resumed from a new cursor."}
	case events.Unknown:
		answer := map[string]any{"status": "ignored", "type": nil}
		if named != "" {
			answer["type"] = named
		}
		return runner.Taken{Code: 200, Answer: answer, Display: "Ignored server message with unknown type."}
	}
	switch {
	case sub == nil:
		return runner.Taken{Code: 410, Answer: map[string]any{"status": "gone"}, Ended: true,
			Display: "Subscription no longer exists, removing route."}
	case sub.Paused != "":
		return runner.Taken{Code: 200, Answer: map[string]any{"status": "ignored", "reason": "The subscription is paused."},
			Display: "Subscription is paused, ignoring event."}
	}
	m.arrived(ctx, cfg, route.Name, body, true)
	// Strip TAG characters from event display fields while keeping the raw cursor and delivery ID intact.
	text, display := events.Text(sub, safetext.StripTagsDeep(body).(map[string]any))
	return runner.Taken{ID: events.DeliveryID(body), Text: text, Display: display}
}

// arrived updates the subscription's stored cursor and delivery count on event arrival.
func (m *Servers) arrived(ctx context.Context, cfg *config.Config, route string, body map[string]any, occurrence bool) {
	if err := m.changeEvents(ctx, cfg, func(state *events.State) error {
		held := state.Subscriptions[route]
		switch {
		case held == nil:
		case occurrence:
			held.Arrived(body, time.Now())
		default:
			if cursor := events.CursorOf(body); cursor != "" {
				held.Cursor = cursor
			}
		}
		return nil
	}); err != nil {
		m.logEvents(route, "failed to update subscription delivery state", err)
	}
}

// Ended updates consecutive failure counts after an event run completes, pausing the subscription after five consecutive failures.
func (s *Subscribing) Ended(record runner.Record) {
	if record.Source == Source || !strings.HasPrefix(record.Origin, "mcp-") || record.Reply.Halt != "" {
		return
	}
	cfg := s.m.config.In(record.Profile)
	if s.m.Subscriptions(cfg).Subscriptions[record.Origin] == nil {
		return
	}
	ok := record.Reply.Failure == "" && !record.Reply.Stopped && !record.Reply.Waiting && record.State == runner.Done
	var paused *events.Subscription
	if err := s.m.changeEvents(context.Background(), cfg, func(state *events.State) error {
		if held := state.Subscriptions[record.Origin]; held != nil && held.Ran(ok) {
			copied := *held
			paused = &copied
		}
		return nil
	}); err != nil {
		s.m.logEvents(record.Origin, "failed to record subscription run outcome", err)
		return
	}
	if paused == nil {
		return
	}
	s.m.release(context.Background(), cfg, paused)
	why := strs.Line(record.Reply.Failure)
	if why == "" {
		why = "run did not finish"
	}
	s.m.tell(cfg, paused, fmt.Sprintf("MCP event '%s' on server '%s' failed %d consecutive runs and was paused (last error: %s). "+
		"Resume it with /mcp-events resume after resolving the issue.", paused.Event, paused.Server, paused.Failures, why))
}

func (s *Subscribing) Delivered(string, runner.Sending) {}
