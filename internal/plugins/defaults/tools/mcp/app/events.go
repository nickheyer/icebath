package app

import (
	"context"
	"slices"
	"strconv"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen listing the event subscriptions on MCP servers
const eventsScreen = Screen + ".events"

// Page listing the event subscriptions in one profile
type subscriptions struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	// Profile chosen when the page opened. An empty value means the profile in use
	profile string
	hub     *cards.Hub
	list    *cards.List
	events  *mcpv1.EventsResponse
	loaded  bool
	err     error
}

// Shows the page, then reads the subscriptions
func (s *subscriptions) open() tea.Cmd {
	t := s.kit.Env.Theme
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "MCP events",
		Glyph:   t.Glyphs.MCP,
		Key:     eventsScreen,
		Context: cards.HubContext,
		Shared:  []string{eventsContext},
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var rows [][]string
			for _, sub := range s.events.GetSubscriptions() {
				rows = append(rows, []string{plain(sub.GetEvent()) + " · " + plain(sub.GetServer()), "", stateOf(sub, s.kit)})
			}
			for _, grant := range s.lone() {
				rows = append(rows, []string{plain(grant.GetEvent()) + " · " + plain(grant.GetServer()), "",
					render.Warm("Allowed for good", s.kit.Env.Theme)})
			}
			return rows
		},
		Detail: func(i int) []string {
			if sub := s.at(i); sub != nil {
				return s.facts(sub)
			}
			if grant := s.grantAt(i); grant != nil {
				return s.allowed(grant)
			}
			return nil
		},
		Empty: func() string {
			return tui.Waiting(s.loaded, s.err, "No event subscriptions yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return s.load() },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			sub := s.at(i)
			if sub == nil {
				if s.grantAt(i) != nil {
					return []wm.Hint{{Action: "mcp.events.forget", Label: "ask again"}}
				}
				return nil
			}
			pause := "pause"
			if sub.GetPaused() != "" {
				pause = "resume"
			}
			hints := []wm.Hint{{Action: "hub.use", Label: pause}, {Action: "hub.remove", Label: "remove"}}
			if sub.GetGranted() {
				hints = append(hints, wm.Hint{Action: "mcp.events.forget", Label: "ask again"})
			}
			return hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				sub := s.at(i)
				if sub == nil {
					return nil
				}
				if sub.GetPaused() != "" {
					return s.act(sub, "resume")
				}
				return s.act(sub, "pause")
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				sub := s.at(i)
				if sub == nil {
					return nil
				}
				l.Confirm(cards.Question{Text: "Unsubscribe from " + plain(sub.GetEvent()) + " on " + plain(sub.GetServer()) + "? Icebath stops this subscription's runs " +
					"and asks the server to cancel the subscription.", Verb: "Remove", Deletes: true}, func() tea.Cmd { return s.act(sub, "remove") })
				return nil
			},
			"mcp.events.forget": func(_ *cards.List, i int) tea.Cmd {
				if sub := s.at(i); sub != nil {
					return s.act(sub, "forget")
				}
				if grant := s.grantAt(i); grant != nil {
					return s.send(&mcpv1.EventActionRequest{Profile: s.profile, Server: grant.GetServer(), Event: grant.GetEvent(), Action: "forget"})
				}
				return nil
			},
		},
	})
	s.list.ToggleDetail()
	hub, cmd := s.kit.Show(eventsScreen, s.list)
	s.hub = hub
	return tea.Batch(cmd, s.load())
}

// Subscription shown on row i, or nil when that row is not a subscription
func (s *subscriptions) at(i int) *mcpv1.EventSubscription {
	subs := s.events.GetSubscriptions()
	if i < 0 || i >= len(subs) {
		return nil
	}
	return subs[i]
}

// Approvals for good that no listed subscription covers, for example one kept after its subscription was removed. They fill the rows after
// the subscriptions
func (s *subscriptions) lone() []*mcpv1.EventGrant {
	var out []*mcpv1.EventGrant
	for _, grant := range s.events.GetGrants() {
		shown := slices.ContainsFunc(s.events.GetSubscriptions(), func(sub *mcpv1.EventSubscription) bool {
			return sub.GetServer() == grant.GetServer() && sub.GetEvent() == grant.GetEvent() && sub.GetDeliver() == grant.GetDeliver()
		})
		if !shown {
			out = append(out, grant)
		}
	}
	return out
}

// Lone approval for good shown on row i, or nil when the row is a subscription or out of range
func (s *subscriptions) grantAt(i int) *mcpv1.EventGrant {
	i -= len(s.events.GetSubscriptions())
	grants := s.lone()
	if i < 0 || i >= len(grants) {
		return nil
	}
	return grants[i]
}

// Reads the subscriptions again. A failed read raises its reason as a toast on the first failure after a good read, so the reads on focus
// do not repeat it
func (s *subscriptions) load() tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		events, err := s.service.Events(s.kit.Env.Ctx, &mcpv1.EventsRequest{Profile: s.profile})
		return func() tea.Cmd {
			told := err != nil && s.err == nil
			s.err, s.loaded = err, true
			if err == nil {
				s.events = events
			}
			s.list.Refresh()
			if told {
				return s.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// Pauses, resumes or removes a subscription, or forgets its approval so the agent asks again, then shows the subscriptions in the answer
func (s *subscriptions) act(sub *mcpv1.EventSubscription, action string) tea.Cmd {
	return s.send(&mcpv1.EventActionRequest{Profile: s.profile, Route: sub.GetRoute(), Action: action})
}

// Sends a change to a subscription or to an approval for good, then shows the subscriptions in the answer
func (s *subscriptions) send(request *mcpv1.EventActionRequest) tea.Cmd {
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*mcpv1.EventActionResponse, error) {
		return s.service.EventAction(context.WithoutCancel(s.kit.Env.Ctx), request)
	}, func(response *mcpv1.EventActionResponse) tea.Cmd {
		s.events = response.GetEvents()
		s.list.Refresh()
		return s.hub.Done(response.GetSaid())
	})
}

// Subscription state text, coloured to match what it means
func stateOf(sub *mcpv1.EventSubscription, kit *tui.Kit) string {
	t := kit.Env.Theme
	word := plain(sub.GetState())
	switch word {
	case "Subscribed":
		return render.Good(word, t)
	case "Paused", "Waiting for the server":
		return render.Dim(word, t)
	}
	return render.Bad(word, t)
}

// Detail lines for a subscription below the rows: what each run does, where the results go, when the agent subscribed, the last delivery,
// when the server grant expires, runs and refreshes that failed in a row with the next retry time, any problem, and whether the event is
// always allowed
func (s *subscriptions) facts(sub *mcpv1.EventSubscription) []string {
	t := s.kit.Env.Theme
	// The agent wrote the instructions and the arguments, and the server words its problem, so each is made safe to draw
	lines := []string{"Each time, a run follows: " + strs.Full(strs.Filled(plain(sub.GetInstructions()), "Summarize what happened.")),
		"Its results go to " + plain(sub.GetDeliver()) + ". Arguments: " + plain(sub.GetArguments()) + "."}
	if at := sub.GetCreated(); at != nil {
		lines = append(lines, strs.Line("The agent subscribed "+strs.On(at.AsTime()))+".")
	}
	if at := sub.GetLastDelivery(); at != nil {
		lines = append(lines, strs.Line("Last delivered "+strs.On(at.AsTime()))+", "+strs.Count(int(sub.GetDeliveries()), "delivery")+" in all.")
	} else {
		lines = append(lines, "Nothing delivered yet.")
	}
	// A grant the server gives for a time, which the refresh loop renews before it runs out
	if at := sub.GetRefreshBefore(); at != nil {
		lines = append(lines, render.Dim(strs.Line("The server's grant expires "+strs.On(at.AsTime()))+", and icebath renews it before then.", t))
	}
	if n := sub.GetFailures(); n > 0 {
		lines = append(lines, render.Warm("Its last "+strconv.Itoa(int(n))+" runs failed in a row.", t))
	}
	if problem := plain(sub.GetProblem()); problem != "" {
		lines = append(lines, render.Bad(strs.Full(problem), t))
	}
	// Server grant refreshes that failed in a row. The refresh loop retries after longer and longer waits
	if n := sub.GetTries(); n > 0 {
		tried := "Its last refresh failed"
		if n > 1 {
			tried = "Its last " + strconv.Itoa(int(n)) + " refreshes failed in a row"
		}
		if at := sub.GetRetryAt(); at != nil {
			tried += ", and icebath tries again " + strs.On(at.AsTime())
		}
		lines = append(lines, render.Warm(strs.Line(tried)+".", t))
	}
	if sub.GetGranted() {
		lines = append(lines, render.Dim("This event is always allowed. The agent can subscribe without asking again.", t))
	}
	return lines
}

// Detail lines for an approval for good that no listed subscription covers: when it was given, where run results would go, and that the
// agent can subscribe again without asking
func (s *subscriptions) allowed(grant *mcpv1.EventGrant) []string {
	t := s.kit.Env.Theme
	given := "This event is always allowed"
	if at := grant.GetApprovedAt(); at != nil {
		given += " " + strs.On(at.AsTime())
	}
	return []string{strs.Line(given) + ", with results delivered to " + plain(grant.GetDeliver()) + ".",
		render.Warm("No active subscription. The agent can subscribe again without asking.", t)}
}
