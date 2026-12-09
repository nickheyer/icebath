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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Name the routes of event subscriptions carry as the feature that keeps them, and the source of the runs that tell of a subscription
const (
	Owner  = "mcp-events"
	Source = "mcp-events"
)

// Utility tools of the events of a server
const (
	listEvents  = "list_event_types"
	subscribe   = "subscribe_event"
	unsubscribe = "unsubscribe_event"
)

// How long a change of the subscriptions waits for another icebath to let go of their file
const eventsWait = 10 * time.Second

// File of the profile's folder its event subscriptions are kept in
func eventsFile(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), events.File)
}

// The event subscriptions of the profile and the grants its person gave, as their file keeps them
func (m *Manager) Subscriptions(cfg *config.Config) *events.State {
	data, _ := os.ReadFile(eventsFile(cfg))
	return events.Read(data)
}

// changeEvents changes the profile's event subscriptions while it holds their file's lock, and saves them when change returns nil
func (m *Manager) changeEvents(ctx context.Context, cfg *config.Config, change func(state *events.State) error) error {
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

// What keeps the routes servers deliver events to
func (m *Manager) router() (runner.Router, error) {
	if m.helpers.Runner == nil {
		return nil, runner.ErrNoRoutes
	}
	return m.helpers.Runner.Router()
}

// The route of the name the subscriptions keep, nil for none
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

// Places the result of each run of a subscription goes, from what subscribe_event was given: the session alone for log or nothing, a chat
// of an app when a chat is named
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

// rpcRefusal returns the error object of a refusal from a server for the model: the code, the message through mcp.Redact, and the data
// when the server sent some, with every number in the digits the server wrote and every string through mcp.Redact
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

// redacted returns a copy of a JSON value that a server sent with mcp.Redact applied to every string in it, map keys included. When two
// keys redact to the same key, the value of the key that sorts later wins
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

// Runs one of the event utilities of a server: its arguments checked before anything is sent, a subscription approved by the user first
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

// What the user reads of an event utility's answer
func eventShown(server, key string, args, result map[string]any) string {
	name, _ := args["name"].(string)
	if failed, ok := result["error"]; ok {
		if object, isObject := failed.(map[string]any); isObject {
			return "The " + server + " server refused: " + strs.Full(fmt.Sprint(object["message"]))
		}
		return strs.Full(fmt.Sprint(failed))
	}
	switch key {
	case listEvents:
		listed, _ := result["events"].([]any)
		subscribed, _ := result["subscriptions"].([]any)
		return fmt.Sprintf("The %s server reports %s and %s.", server, strs.Count(len(listed), "event type"), strs.Count(len(subscribed), "subscription"))
	case subscribe:
		return "Subscribed to " + name + " of the " + server + " server. Each time it happens a run follows your instructions."
	}
	return "Unsubscribed from " + name + " of the " + server + " server."
}

// Asks the user of the call to approve a subscription, as alpha asked each time. One they allowed always for its event and place asks
// no more. The refusal the model is told, empty once approved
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
	// The approval hooks hear of the consent asked and of the answer, as of any approval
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
			return failure("The approval could not be kept: " + strs.Full(err.Error()))
		}
	}
	points.Fire(context.WithoutCancel(ctx), env.Config, hooks.Approved{Approval: asked, Choice: choice})
	if choice != "once" && choice != "always" {
		return refused
	}
	return ""
}

// The event types the server tells of, from at most twenty pages, with the profile's subscriptions to it. A note when there were more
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

// eventType returns an event type that a server listed in the form the model reads: every string in it, map keys included, without
// Unicode TAG characters through term.StripTagsDeep, as in a resource list. The name stays exact through exact, because subscribe_event
// sends it back and the server matches it. The input schema goes through annotations, as the input schema of a server tool does, so the
// argument names and the values that the server matches stay exact while its free text loses the hidden characters
func eventType(event any) any {
	fields, ok := event.(map[string]any)
	if !ok || fields == nil {
		return term.StripTagsDeep(event)
	}
	out := term.StripTagsDeep(fields).(map[string]any)
	name, named := fields["name"].(string)
	if named {
		out["name"] = exact(name, "event name")
	}
	if schema, ok := fields["inputSchema"]; ok {
		out["inputSchema"], _ = annotations(schema, "event "+strconv.Quote(name), false, false, false)
	}
	return out
}

// Keeps the route the server delivers the event to, then subscribes at the server. The route as it was put back when the server refuses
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
			p.warnEvents(server, "releasing the subscription "+route+" after its route was removed failed", err)
		}
		return map[string]any{"error": fmt.Sprintf("The subscription to '%s' was removed while it was being made.", name)}, nil
	}
	p.m.wake(p.profile, server)
	// The server writes refreshBefore, so the model reads it without Unicode TAG characters
	refresh := any(nil)
	if answer.RefreshBefore != "" {
		refresh = term.StripTags(answer.RefreshBefore)
	}
	return map[string]any{"subscribed": map[string]any{"name": name, "arguments": arguments, "deliver": sub.Deliver, "refreshBefore": refresh}}, nil
}

// Unsubscribes at the address the subscription was granted at and takes its route out, though the server dropped it already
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

// Takes the subscription of the route out of the profile's, with its route
func (m *Manager) forget(ctx context.Context, cfg *config.Config, route string) error {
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

// Takes the subscriptions and grants of a server out as it goes from the profile's settings, with their routes. The server can no longer
// be asked to end them, so they lapse there
func (m *Manager) vanished(cfg *config.Config, server string) {
	var routes []string
	if err := m.changeEvents(context.Background(), cfg, func(state *events.State) error {
		routes = state.Vanished(server)
		return nil
	}); err != nil {
		m.logEvents(server, "its event subscriptions could not be removed with it", err)
		return
	}
	router, err := m.router()
	if err != nil {
		return
	}
	for _, route := range routes {
		if _, err := router.Drop(context.Background(), cfg, route); err != nil {
			m.logEvents(server, "the route "+route+" could not be removed with it", err)
		}
	}
}

// Changes one subscription of the profile as a user asks: pause, resume or remove. Or forgets the grants of its event. What was done, in
// a sentence
func (m *Manager) EventAction(ctx context.Context, cfg *config.Config, route, action string) (string, error) {
	sub := m.Subscriptions(cfg).Subscriptions[route]
	if sub == nil {
		return "", fmt.Errorf("There is no event subscription %s. /mcp-events lists them.", route)
	}
	what := sub.Event + " of the " + sub.Server + " server"
	switch action {
	case "remove":
		m.release(ctx, cfg, sub)
		if err := m.forget(ctx, cfg, route); err != nil {
			return "", err
		}
		return "Removed the subscription to " + what + ".", nil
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
			return "Paused the subscription to " + what + ". It no longer runs, and the server lets it lapse.", nil
		}
		m.wake(cfg.Profile(), sub.Server)
		return "Resumed the subscription to " + what + ". It is subscribed again as the server connects.", nil
	case "forget":
		return m.Revoke(ctx, cfg, sub.Server, sub.Event)
	}
	return "", fmt.Errorf("A subscription can be paused, resumed or removed, or its approval forgotten, not %s.", action)
}

// Asks the server to end the subscription while it is connected, so it delivers no more. A server not connected lets it lapse
func (m *Manager) release(ctx context.Context, cfg *config.Config, sub *events.Subscription) {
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

// Forgets that the user allowed the event of the server for good, to every place it goes to, so the agent asks again before it
// subscribes to it, whether or not a subscription to it runs. What was done, in a sentence
func (m *Manager) Revoke(ctx context.Context, cfg *config.Config, server, event string) (string, error) {
	if server == "" || event == "" {
		return "", errors.New("Give the MCP server and the event to forget the approval for.")
	}
	removed := 0
	err := m.changeEvents(ctx, cfg, func(state *events.State) error {
		removed = state.Revoke(server, event)
		return nil
	})
	if err != nil {
		return "", err
	}
	what := event + " of the " + server + " server"
	if removed == 0 {
		return "You had not allowed " + what + " for good, so nothing changed.", nil
	}
	return "The agent asks you again before it subscribes to " + what + ".", nil
}

// Why servers can't deliver events to the profile now, a sentence, empty when they can
func (m *Manager) Unreachable(cfg *config.Config) string {
	router, err := m.router()
	if err != nil {
		return err.Error()
	}
	_, why := router.Address(cfg, Owner)
	return why
}

// How a subscription stands, in the words every page and command shows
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

// Subscriptions of the profile in the order a user reads them: by server, then event
func (m *Manager) EventsOf(cfg *config.Config) []*events.Subscription {
	subs := m.Subscriptions(cfg).Of("")
	slices.SortStableFunc(subs, func(a, b *events.Subscription) int {
		return cmp.Or(strings.Compare(a.Server, b.Server), strings.Compare(a.Event, b.Event), strings.Compare(a.Route, b.Route))
	})
	return subs
}
