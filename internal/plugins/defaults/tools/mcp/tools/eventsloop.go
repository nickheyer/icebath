package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Wake channels of the refresh loops of event subscriptions running, by profile and server
type wakers struct {
	mu   sync.Mutex
	held map[[2]string]map[chan struct{}]bool
}

// Wakes the refresh loops of the server of the profile, so a new or resumed subscription is kept up at once
func (m *Manager) wake(profile, server string) {
	m.wakers.mu.Lock()
	defer m.wakers.mu.Unlock()
	for wake := range m.wakers.held[[2]string{profile, server}] {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// Logs a failure of the event subscriptions of a server
func (p *pool) warnEvents(server, what string, err error) {
	p.m.logEvents(server, what, err)
}

// logEvents logs a failure of the event subscriptions of a server. A failure may carry what the server said, so it shows through
// mcp.Redact
func (m *Manager) logEvents(server, what string, err error) {
	log.Warn().Str("server", server).Str("error", mcp.Redact(err.Error())).Msg("MCP events: " + what)
}

// Starts keeping up the event subscriptions of a server whose settings opt in for as long as its session lives: every one subscribed again
// at once, then each as its grant comes due, a failure tried again later. What stops it, which waits for it to end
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

// One pass over the subscriptions of the server: those due, every one when forced, subscribed again. When the next comes due
func (p *pool) refresh(ctx context.Context, srv *server, session *mcp.Session, force bool) time.Time {
	router, err := p.m.router()
	if err != nil {
		return time.Now().Add(events.MaxWait)
	}
	next := events.Never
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

// Subscribes the route again under the server's lock, reading it again: a route a user removed released at the server and forgotten, one
// turned off left to lapse. A refusal for good ends it and tells its places, another failure is tried again later. When it comes due next
func (p *pool) renew(ctx context.Context, srv *server, session *mcp.Session, router runner.Router, route string) time.Time {
	if err := srv.lock(ctx); err != nil {
		return time.Now().Add(events.MinWait)
	}
	defer srv.unlock()
	sub := p.m.Subscriptions(p.cfg).Subscriptions[route]
	if sub == nil || sub.Paused != "" {
		return events.Never
	}
	kept := keptRoute(router, p.cfg, route)
	switch {
	case kept == nil:
		p.releaseAt(ctx, srv, session, sub, sub.URL)
		if err := p.m.forget(ctx, p.cfg, route); err != nil {
			p.warnEvents(srv.name, "forgetting the subscription "+route+" whose webhook was removed failed", err)
		}
		return events.Never
	case kept.Disabled:
		return events.Never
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
			p.warnEvents(srv.name, "event subscription "+route+" refused by the server, so it is removed", err)
			p.m.tell(p.cfg, sub, fmt.Sprintf("MCP server '%s' refused the subscription to '%s' (%s), so it ended. Subscribe again to keep "+
				"receiving these events.", sub.Server, sub.Event, mcp.Redact(strs.Line(failed.Message))))
			if err := p.m.forget(ctx, p.cfg, route); err != nil {
				p.warnEvents(srv.name, "removing the refused subscription "+route+" failed", err)
			}
			return events.Never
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
		return events.Never
	}
	return due
}

// failedRefresh notes a refresh of the route that failed, backs off its next try and returns when that try comes. The failure may carry
// what the server said, so /mcp-events, the status rows and the doctor get it through mcp.Redact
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
		p.warnEvents(server, "saving the failed refresh for "+route+" failed", cerr)
	}
	p.warnEvents(server, fmt.Sprintf("refreshing event subscription %s failed (attempt %d, next in %s)", route, tries, strs.Span(wait)), err)
	return retry
}

// Asks the server to end a subscription delivered to the address, as its route went while it was kept up
func (p *pool) releaseAt(ctx context.Context, srv *server, session *mcp.Session, sub *events.Subscription, address string) {
	if address == "" {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout(srv.currentSpec()))
	defer cancel()
	if _, err := session.EventCall(callCtx, mcp.MethodEventsUnsubscribe, events.Release(sub, address)); err != nil {
		if failed, ok := errors.AsType[*mcp.RPCError](err); !ok || failed.Code != events.CodeNotFound {
			p.warnEvents(srv.name, "releasing the subscription "+sub.Route+" after its route was removed failed", err)
		}
	}
}

// Delivers a notice of a subscription to the places its runs deliver to, through a run so a place that failed is tried again. Logged alone
// for a subscription whose runs stay in their sessions
func (m *Manager) tell(cfg *config.Config, sub *events.Subscription, words string) {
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
		m.logEvents(sub.Server, "a notice for the subscription "+sub.Route+" could not be delivered", err)
	}
}

// What takes the deliveries of event subscriptions and hears how their runs went: a registrant of the runner host
type Subscribing struct {
	m *Manager
}

// The registrant that takes the deliveries of the event subscriptions of every profile
func (m *Manager) Subscribing() *Subscribing {
	return &Subscribing{m: m}
}

func (s *Subscribing) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "MCP events"}}
}

func (s *Subscribing) Owns() string { return Owner }

// What to make of what a server posted to the route of a subscription: the challenge of a check echoed, an end taken as the end of the
// subscription and told, a gap's fresh cursor kept, an envelope of no known kind left. An occurrence's cursor kept and the run of it made,
// its data fenced as data
func (s *Subscribing) Take(ctx context.Context, cfg *config.Config, route runner.Route, payload any) runner.Taken {
	body, ok := payload.(map[string]any)
	if !ok {
		return runner.Taken{Code: 400, Answer: map[string]any{"error": "The event is not a JSON object."}, Display: "Refused a post that is not a JSON object."}
	}
	m := s.m
	sub := m.Subscriptions(cfg).Subscriptions[route.Name]
	kind, named := events.Kind(body)
	switch kind {
	case events.Verification:
		challenge, ok := events.Challenge(body)
		if !ok {
			return runner.Taken{Code: 400, Answer: map[string]any{"error": "Invalid verification challenge"},
				Display: "Refused a route check with a missing or oversized challenge."}
		}
		log.Info().Str("route", route.Name).Msg("MCP event route answered the server's verification challenge")
		return runner.Taken{Code: 200, Answer: map[string]any{"challenge": challenge}, Display: "Answered the server's route check."}
	case events.Terminated:
		// The reason is the server's own message, which the user, the places the runs deliver to and the log read
		reason := mcp.Redact(strs.Line(events.Ending(body)))
		taken := runner.Taken{Code: 200, Answer: map[string]any{"status": "terminated"}, Ended: true, Display: "The server ended the subscription: " +
			reason}
		if sub != nil {
			taken.Tell = fmt.Sprintf("MCP server '%s' ended the subscription to '%s': %s. Subscribe again to keep receiving these events.", sub.Server,
				sub.Event, reason)
			log.Warn().Str("server", sub.Server).Str("route", route.Name).Str("event", sub.Event).Msg("MCP server ended an event subscription: " + reason)
		}
		if err := m.changeEvents(ctx, cfg, func(state *events.State) error {
			delete(state.Subscriptions, route.Name)
			return nil
		}); err != nil {
			m.logEvents(route.Name, "forgetting a subscription the server ended failed", err)
		}
		return taken
	case events.Gap:
		if cursor := events.CursorOf(body); cursor != "" {
			m.arrived(ctx, cfg, route.Name, map[string]any{"cursor": cursor}, false)
		}
		log.Warn().Str("route", route.Name).Msg("MCP event route: the server skipped events (gap), so it resumes from a fresh cursor")
		return runner.Taken{Code: 200, Answer: map[string]any{"status": "gap"}, Display: "The server skipped events and resumes from a fresh cursor."}
	case events.Unknown:
		answer := map[string]any{"status": "ignored", "type": nil}
		if named != "" {
			answer["type"] = named
		}
		return runner.Taken{Code: 200, Answer: answer, Display: "Ignored a server message with an unknown kind."}
	}
	switch {
	case sub == nil:
		return runner.Taken{Code: 410, Answer: map[string]any{"status": "gone"}, Ended: true,
			Display: "The subscription this route was made for is gone, so the route is taken out."}
	case sub.Paused != "":
		return runner.Taken{Code: 200, Answer: map[string]any{"status": "ignored", "reason": "The subscription is paused."},
			Display: "The subscription is paused, so the event runs nothing."}
	}
	m.arrived(ctx, cfg, route.Name, body, true)
	// The run reads the event's id, time and data without Unicode TAG characters, as it reads the result of a server tool. The cursor and
	// the id that makes a resent event the same come from the body as the server sent it
	text, display := events.Text(sub, term.StripTagsDeep(body).(map[string]any))
	return runner.Taken{ID: events.DeliveryID(body), Text: text, Display: display}
}

// Notes what came to the route of a subscription: its cursor, and for an occurrence its delivery
func (m *Manager) arrived(ctx context.Context, cfg *config.Config, route string, body map[string]any, occurrence bool) {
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
		m.logEvents(route, "keeping what came to the route failed", err)
	}
}

// Hears how the run of an occurrence went: a run that went well clears the failures of its subscription, one that failed counts, and the
// fifth failure in a row pauses the subscription and tells its places. A run the host stopped, as icebath paused or stopped, counts not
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
		s.m.logEvents(record.Origin, "saving a subscription run's result failed", err)
		return
	}
	if paused == nil {
		return
	}
	s.m.release(context.Background(), cfg, paused)
	why := strs.Line(record.Reply.Failure)
	if why == "" {
		why = "it did not end"
	}
	s.m.tell(cfg, paused, fmt.Sprintf("The runs of MCP event '%s' of server '%s' failed %d times in a row, so the subscription is paused; the "+
		"last one: %s. Resume it with /mcp-events resume once the problem is fixed.", paused.Event, paused.Server, paused.Failures, why))
}

func (s *Subscribing) Delivered(string, runner.Sending) {}
