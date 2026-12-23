package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Owner and Source identify MCP event subscription routes and triggered runs.
const (
	Owner  = "mcp-events"
	Source = "mcp-events"
)

// Utility tool names for MCP event subscriptions.
const (
	listEvents  = "list_event_types"
	subscribe   = "subscribe_event"
	unsubscribe = "unsubscribe_event"
)

// eventsWait bounds lock acquisition when updating the profile's event subscriptions file.
const eventsWait = 10 * time.Second

// eventsFile returns the event subscriptions state file path for cfg's profile.
func eventsFile(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), events.File)
}

// Subscriptions loads the current event subscriptions and grants for the active profile.
func (m *Servers) Subscriptions(cfg *config.Config) *events.State {
	data, _ := os.ReadFile(eventsFile(cfg))
	return events.Read(data)
}

// changeEvents updates the profile's event subscriptions under an exclusive file lock.
func (m *Servers) changeEvents(ctx context.Context, cfg *config.Config, change func(state *events.State) error) error {
	path := eventsFile(cfg)
	release, err := fsx.Lock(ctx, path+".lock", eventsWait)
	if err != nil {
		return err
	}
	defer release()
	data, _ := os.ReadFile(path)
	state := events.Read(data)
	if err := change(state); err != nil {
		return err
	}
	return fsx.Write(path, state.Bytes(), 0o600)
}

// router returns the runner router used to manage event webhook routes.
func (m *Servers) router() (runner.Router, error) {
	if m.helpers.Runner == nil {
		return nil, runner.ErrNoRoutes
	}
	return m.helpers.Runner.Router()
}

// keptRoute returns the named MCP-owned route for cfg's profile, or nil if missing.
func keptRoute(router runner.Router, cfg *config.Config, name string) *runner.Route {
	routes, err := router.Kept(cfg, Owner)
	if err != nil {
		return nil
	}
	for i := range routes {
		if routes[i].Name == name {
			return &routes[i]
		}
	}
	return nil
}

// deliverOf resolves the target delivery destination from subscribe_event arguments.
func deliverOf(args map[string]any) string {
	deliver, _ := args["deliver"].(string)
	deliver = strings.TrimSpace(deliver)
	if deliver == "" || strings.EqualFold(deliver, "log") {
		return runner.Local
	}
	if chat, _ := args["deliver_chat_id"].(string); strings.TrimSpace(chat) != "" {
		return deliver + ":" + strings.TrimSpace(chat)
	}
	return deliver
}

// rpcRefusal formats a server RPC error with redacted strings and preserved numeric precision.
func rpcRefusal(e *mcp.RPCError) map[string]any {
	out := map[string]any{"code": e.Code, "message": mcp.Redact(e.Message)}
	if len(e.Data) > 0 && string(e.Data) != "null" {
		decoder := json.NewDecoder(bytes.NewReader(e.Data))
		decoder.UseNumber()
		var data any
		if decoder.Decode(&data) == nil {
			out["data"] = redacted(data)
		}
	}
	return out
}

// redacted recursively applies mcp.Redact to all string keys and values in a decoded JSON value.
func redacted(v any) any {
	switch x := v.(type) {
	case string:
		return mcp.Redact(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redacted(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for _, key := range slices.Sorted(maps.Keys(x)) {
			out[mcp.Redact(key)] = redacted(x[key])
		}
		return out
	}
	return v
}

// eventUtility validates arguments, requests subscription consent if needed, and executes an event utility call.
func (p *pool) eventUtility(ctx context.Context, call *tools.Call, server, key string) string {
	p.mu.Lock()
	srv := p.servers[server]
	p.mu.Unlock()
	if srv == nil {
		return failure(fmt.Sprintf("MCP server '%s' is not connected", server))
	}
	s := srv.currentSpec()
	timeout := p.timeout(s)
	live, err := p.live(ctx, server, min(5*time.Second, timeout))
	if err != nil || live == nil {
		return failure(fmt.Sprintf("MCP server '%s' is not connected", server))
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	if _, ok := args["name"].(string); key != listEvents && !ok {
		return failure("Missing required parameter 'name'")
	}
	if invalid := events.Check(args); invalid != "" && (key == subscribe || strings.HasPrefix(invalid, "'arguments'")) {
		return failure(invalid)
	}
	if key == subscribe {
		if denied := p.consent(ctx, call, s, args); denied != "" {
			return denied
		}
	}
	// Subscribing and unsubscribing change the server's subscriptions, so each reports its start here, after any consent it waited for.
	if key != listEvents {
		call.Starting(ctx)
	}
	once := func() (string, error) {
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := live.lock(callCtx); err != nil {
			return "", err
		}
		defer live.unlock()
		live.called()
		_, session, _ := live.snapshot()
		if session == nil {
			return "", fmt.Errorf("MCP server '%s' has no active session", server)
		}
		var result map[string]any
		var err error
		switch key {
		case listEvents:
			result, err = p.listEventTypes(callCtx, session, server)
		case subscribe:
			result, err = p.subscribe(callCtx, session, server, args)
		default:
			result, err = p.unsubscribe(callCtx, session, server, args)
		}
		if err != nil {
			return "", err
		}
		call.Display = eventShown(server, key, args, result)
		return tools.JSON(result), nil
	}
	method := map[string]string{listEvents: mcp.MethodEventsList, subscribe: mcp.MethodEventsSubscribe, unsubscribe: mcp.MethodEventsUnsubscribe}
	return told(call, server, p.dispatch(ctx, live, method[key], once, key == listEvents, false))
}

// eventShown formats a short user-facing summary of an event utility result.
func eventShown(server, key string, args, result map[string]any) string {
	name, _ := args["name"].(string)
	if failed, ok := result["error"]; ok {
		if object, isObject := failed.(map[string]any); isObject {
			return "Server " + server + " refused: " + strs.Full(fmt.Sprint(object["message"]))
		}
		return strs.Full(fmt.Sprint(failed))
	}
	switch key {
	case listEvents:
		listed, _ := result["events"].([]any)
		subscribed, _ := result["subscriptions"].([]any)
		return fmt.Sprintf("Server %s reports %s and %s.", server, strs.Count(len(listed), "event type"), strs.Count(len(subscribed), "subscription"))
	case subscribe:
		return "Subscribed to " + name + " on " + server + ". Each occurrence starts a run with your instructions."
	}
	return "Unsubscribed from " + name + " on " + server + "."
}

// consent prompts the user to approve an event subscription unless already granted, returning an error payload if declined.
func (p *pool) consent(ctx context.Context, call *tools.Call, s *spec, args map[string]any) string {
	name, _ := args["name"].(string)
	deliver := deliverOf(args)
	if p.m.Subscriptions(p.cfg).Granted(s.Name, name, deliver) {
		return ""
	}
	refused := failure("The user did not approve this event subscription. Do not retry without explicit user direction.")
	env := call.Env
	if env == nil || env.Clarify == nil {
		return refused
	}
	shown, _ := args["deliver"].(string)
	target := fmt.Sprintf("'%s'", cmp.Or(strings.TrimSpace(shown), "log"))
	if chat, _ := args["deliver_chat_id"].(string); chat != "" {
		target = fmt.Sprintf("'%s' chat %s", cmp.Or(strings.TrimSpace(shown), "log"), chat)
	}
	instructions, _ := args["instructions"].(string)
	instructions = cmp.Or(strings.TrimSpace(instructions), "Summarize what happened.")
	dumped, _ := json.Marshal(events.Arguments(args))
	message := fmt.Sprintf("Subscribe to MCP event '%s' from server '%s'? Each event starts an unattended agent run that follows the "+
		"instructions below and sends its result to %s.", name, s.Name, target)
	detail := fmt.Sprintf("Instructions: %s\nArguments: %s", instructions, dumped)
	// Fire approval hooks around the subscription confirmation prompt.
	points, turn := p.m.helpers.Hooks, hooks.TurnOf(ctx)
	asked := hooks.Approval{Command: message, Description: detail, Key: "mcp_event_subscription", Keys: []string{"mcp_event_subscription"},
		SessionKey: turn.Session, Surface: "mcp-events/" + s.Name, Session: turn.Session, Turn: turn.ID, Call: hooks.CallOf(ctx)}
	points.Fire(ctx, env.Config, asked)
	askCtx, cancel := context.WithTimeout(ctx, s.Elicitation.Timeout)
	defer cancel()
	always := "Always for this event"
	reply, err := env.Clarify(askCtx, []tools.Question{{ID: "subscribe", Text: message + "\n\n" + detail, Choices: []string{"Subscribe", always,
		"Decline"}}})
	answer, choice := "", "deny"
	switch {
	case err != nil:
		choice = "cancelled"
	case reply.Outcome == tools.TimedOut:
		choice = "timeout"
	case reply.Outcome == tools.Submitted && len(reply.Answers["subscribe"]) > 0:
		answer = reply.Answers["subscribe"][0]
	}
	switch answer {
	case "Subscribe":
		choice = "once"
	case always:
		choice = "always"
		if err := p.m.changeEvents(ctx, p.cfg, func(state *events.State) error {
			state.Grant(s.Name, name, deliver, time.Now())
			return nil
		}); err != nil {
			return failure("Could not save approval: " + strs.Full(err.Error()))
		}
	}
	points.Fire(context.WithoutCancel(ctx), env.Config, hooks.Approved{Approval: asked, Choice: choice})
	if choice != "once" && choice != "always" {
		return refused
	}
	return ""
}

// listEventTypes fetches up to events.MaxPages of event types and pairs them with the profile's active subscriptions.
func (p *pool) listEventTypes(ctx context.Context, session *mcp.Session, server string) (map[string]any, error) {
	listed := []any{}
	cursor := ""
	pages := 0
	for {
		page, err := session.ListEvents(ctx, cursor)
		if err != nil {
			return nil, err
		}
		pages++
		for _, raw := range page.Events {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			var event any
			if decoder.Decode(&event) == nil {
				listed = append(listed, eventType(event))
			}
		}
		if cursor = page.NextCursor; cursor == "" || pages >= events.MaxPages {
			break
		}
	}
	subscribed := []any{}
	for _, sub := range p.m.Subscriptions(p.cfg).Of(server) {
		entry := map[string]any{"name": sub.Event, "arguments": sub.Args, "deliver": sub.Deliver, "refreshBefore": nil}
		if !sub.Expires.IsZero() {
			entry["refreshBefore"] = sub.Expires.UTC().Format(time.RFC3339)
		}
		if sub.Paused != "" {
			entry["enabled"] = false
		}
		subscribed = append(subscribed, entry)
	}
	out := map[string]any{"events": listed, "subscriptions": subscribed}
	if cursor != "" {
		out["truncated"] = fmt.Sprintf("The server has more than %d pages of event types. These are the first %d.", events.MaxPages, len(listed))
	}
	return out, nil
}

// eventType strips Unicode TAG characters from event metadata while preserving exact event names and schema keys.
func eventType(event any) any {
	fields, ok := event.(map[string]any)
	if !ok || fields == nil {
		return safetext.StripTagsDeep(event)
	}
	out := safetext.StripTagsDeep(fields).(map[string]any)
	name, named := fields["name"].(string)
	if named {
		out["name"] = exact(name, "event name")
	}
	if schema, ok := fields["inputSchema"]; ok {
		out["inputSchema"], _ = annotations(schema, "event "+strconv.Quote(name), false, false, false)
	}
	return out
}

// subscribe registers a webhook route and subscribes to the event on the server, rolling back the route on failure.
func (p *pool) subscribe(ctx context.Context, session *mcp.Session, server string, args map[string]any) (map[string]any, error) {
	router, err := p.m.router()
	if err != nil {
		return map[string]any{"error": err.Error()}, nil
	}
	name, _ := args["name"].(string)
	arguments := events.Arguments(args)
	route := events.RouteName(server, name, arguments)
	address, unreachable := router.Address(p.cfg, route)
	if unreachable != "" {
		return map[string]any{"error": "MCP events need the webhook listener reachable over HTTPS. " + unreachable}, nil
	}
	existing := p.m.Subscriptions(p.cfg).Subscriptions[route]
	if existing != nil && existing.Paused == events.ByPerson {
		return map[string]any{"error": fmt.Sprintf("The subscription to '%s' with these arguments is paused. Resume it in /mcp-events to have "+
			"it run again.", name)}, nil
	}
	prior := keptRoute(router, p.cfg, route)
	kept := runner.Route{Name: route, Owner: Owner, Description: fmt.Sprintf("MCP event %s from %s", name, server), Secret: events.Secret(),
		Deliver: deliverOf(args)}
	if prior != nil {
		kept.Secret, kept.Created = prior.Secret, prior.Created
	}
	if err := router.Keep(ctx, p.cfg, kept); err != nil {
		return map[string]any{"error": strs.Full(err.Error())}, nil
	}
	instructions, _ := args["instructions"].(string)
	sub := &events.Subscription{Route: route, Server: server, Event: name, Args: arguments, Created: time.Now().UTC()}
	if existing != nil {
		copied := *existing
		sub = &copied
		sub.Paused, sub.Failures = "", 0
	}
	sub.Instructions, sub.Deliver = strings.TrimSpace(instructions), kept.Deliver
	result, err := session.EventCall(ctx, mcp.MethodEventsSubscribe, events.Params(sub, address, kept.Secret))
	if err != nil {
		if prior != nil {
			err = errors.Join(err, router.Keep(context.WithoutCancel(ctx), p.cfg, *prior))
		} else {
			_, dropped := router.Drop(context.WithoutCancel(ctx), p.cfg, route)
			err = errors.Join(err, dropped)
		}
		if failed, ok := errors.AsType[*mcp.RPCError](err); ok {
			return map[string]any{"error": rpcRefusal(failed)}, nil
		}
		return nil, err
	}
	answer := events.Answered(result)
	sub.Take(answer, address, time.Now())
	stored := false
	if err := p.m.changeEvents(ctx, p.cfg, func(state *events.State) error {
		if keptRoute(router, p.cfg, route) != nil {
			state.Subscriptions[route], stored = sub, true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !stored {
		if _, err := session.EventCall(ctx, mcp.MethodEventsUnsubscribe, events.Release(sub, address)); err != nil {
			p.warnEvents(server, "failed to release subscription "+route+" after route removal", err)
		}
		return map[string]any{"error": fmt.Sprintf("The subscription to '%s' was removed while it was being made.", name)}, nil
	}
	p.m.wake(p.profile, server)
	// Strip Unicode TAG characters from server-supplied refreshBefore before returning it.
	refresh := any(nil)
	if answer.RefreshBefore != "" {
		refresh = safetext.StripTags(answer.RefreshBefore)
	}
	return map[string]any{"subscribed": map[string]any{"name": name, "arguments": arguments, "deliver": sub.Deliver, "refreshBefore": refresh}}, nil
}

// unsubscribe cancels the subscription on the server and removes its local state and route.
func (p *pool) unsubscribe(ctx context.Context, session *mcp.Session, server string, args map[string]any) (map[string]any, error) {
	name, _ := args["name"].(string)
	arguments := events.Arguments(args)
	route := events.RouteName(server, name, arguments)
	sub := p.m.Subscriptions(p.cfg).Subscriptions[route]
	if sub == nil {
		return map[string]any{"error": fmt.Sprintf("No subscription to '%s' with these arguments on '%s'", name, server)}, nil
	}
	address := sub.URL
	if address == "" {
		if router, err := p.m.router(); err == nil {
			address, _ = router.Address(p.cfg, route)
		}
	}
	if _, err := session.EventCall(ctx, mcp.MethodEventsUnsubscribe, events.Release(sub, address)); err != nil {
		failed, isRefusal := errors.AsType[*mcp.RPCError](err)
		if !isRefusal {
			return nil, err
		}
		if failed.Code != events.CodeNotFound {
			p.warnEvents(server, "events/unsubscribe for "+route+" failed", err)
		}
	}
	if err := p.m.forget(ctx, p.cfg, route); err != nil {
		return nil, err
	}
	return map[string]any{"unsubscribed": map[string]any{"name": name, "arguments": arguments}}, nil
}

// forget deletes a subscription from state and drops its webhook route.
func (m *Servers) forget(ctx context.Context, cfg *config.Config, route string) error {
	err := m.changeEvents(ctx, cfg, func(state *events.State) error {
		delete(state.Subscriptions, route)
		return nil
	})
	if router, rerr := m.router(); rerr == nil {
		_, dropped := router.Drop(context.WithoutCancel(ctx), cfg, route)
		err = errors.Join(err, dropped)
	}
	return err
}

// vanished removes all subscriptions, grants, and routes for a server removed from configuration.
func (m *Servers) vanished(cfg *config.Config, server string) {
	var routes []string
	if err := m.changeEvents(context.Background(), cfg, func(state *events.State) error {
		routes = state.Vanished(server)
		return nil
	}); err != nil {
		m.logEvents(server, "failed to remove event subscriptions", err)
		return
	}
	router, err := m.router()
	if err != nil {
		return
	}
	for _, route := range routes {
		if _, err := router.Drop(context.Background(), cfg, route); err != nil {
			m.logEvents(server, "failed to remove route "+route, err)
		}
	}
}

// EventAction pauses, resumes, removes, or revokes approval for an event subscription and returns a summary sentence.
func (m *Servers) EventAction(ctx context.Context, cfg *config.Config, route, action string) (string, error) {
	sub := m.Subscriptions(cfg).Subscriptions[route]
	if sub == nil {
		return "", fmt.Errorf("No event subscription %q exists. Run /mcp-events to list subscriptions.", route)
	}
	what := sub.Event + " on " + sub.Server
	switch action {
	case "remove":
		m.release(ctx, cfg, sub)
		if err := m.forget(ctx, cfg, route); err != nil {
			return "", err
		}
		return "Removed subscription to " + what + ".", nil
	case "pause", "resume":
		paused := action == "pause"
		err := m.changeEvents(ctx, cfg, func(state *events.State) error {
			if held := state.Subscriptions[route]; held != nil {
				held.Paused, held.Failures = "", 0
				if paused {
					held.Paused = events.ByPerson
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		if paused {
			m.release(ctx, cfg, sub)
			return "Paused subscription to " + what + ". It will not run until resumed.", nil
		}
		m.wake(cfg.Profile(), sub.Server)
		return "Resumed subscription to " + what + ". It will re-subscribe when the server connects.", nil
	case "forget":
		return m.Revoke(ctx, cfg, sub.Server, sub.Event)
	}
	return "", fmt.Errorf("Unknown action %q: use pause, resume, remove, or forget.", action)
}

// release sends an unsubscribe request to the server if currently connected.
func (m *Servers) release(ctx context.Context, cfg *config.Config, sub *events.Subscription) {
	p := m.pool(cfg)
	p.mu.Lock()
	srv := p.servers[sub.Server]
	p.mu.Unlock()
	if srv == nil || sub.URL == "" {
		return
	}
	_, session, _ := srv.snapshot()
	if session == nil {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, p.timeout(srv.currentSpec()))
	defer cancel()
	if err := srv.lock(callCtx); err != nil {
		return
	}
	defer srv.unlock()
	if _, err := session.EventCall(callCtx, mcp.MethodEventsUnsubscribe, events.Release(sub, sub.URL)); err != nil {
		if failed, ok := errors.AsType[*mcp.RPCError](err); !ok || failed.Code != events.CodeNotFound {
			p.warnEvents(sub.Server, "events/unsubscribe for "+sub.Route+" failed", err)
		}
	}
}

// Revoke clears stored standing approvals for a server event so future subscriptions ask for consent again.
func (m *Servers) Revoke(ctx context.Context, cfg *config.Config, server, event string) (string, error) {
	if server == "" || event == "" {
		return "", errors.New("Specify both the MCP server and event name to revoke approval.")
	}
	removed := 0
	err := m.changeEvents(ctx, cfg, func(state *events.State) error {
		removed = state.Revoke(server, event)
		return nil
	})
	if err != nil {
		return "", err
	}
	what := event + " on " + server
	if removed == 0 {
		return "No standing approval existed for " + what + ".", nil
	}
	return "Future subscriptions to " + what + " will ask for approval again.", nil
}

// Unreachable returns an error string if the event webhook listener cannot be reached, or empty if reachable.
func (m *Servers) Unreachable(cfg *config.Config) string {
	router, err := m.router()
	if err != nil {
		return err.Error()
	}
	_, why := router.Address(cfg, Owner)
	return why
}

// EventState returns a display label for a subscription's current state.
func EventState(sub *events.Subscription) string {
	switch {
	case sub.Paused == events.ByPerson:
		return "Paused"
	case sub.Paused == events.ByFailures:
		return "Paused after failing runs"
	case sub.Tries > 0:
		return "Refresh failing"
	case sub.Granted.IsZero():
		return "Waiting for the server"
	}
	return "Subscribed"
}

// EventsOf returns all event subscriptions for cfg's profile sorted by server, event, and route.
func (m *Servers) EventsOf(cfg *config.Config) []*events.Subscription {
	subs := m.Subscriptions(cfg).Of("")
	slices.SortStableFunc(subs, func(a, b *events.Subscription) int {
		return cmp.Or(strings.Compare(a.Server, b.Server), strings.Compare(a.Event, b.Event), strings.Compare(a.Route, b.Route))
	})
	return subs
}
