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
	// Target profile name. Empty uses the active profile.
	profile      string
	hub          *cards.Hub
	list         *cards.List
	events       *mcpv1.EventsResponse
	loaded       bool
	err          error
	asked, heard uint64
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

// lone returns persistent event grants without a matching active subscription.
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

// grantAt returns the unattached grant at list index i, or nil.
func (s *subscriptions) grantAt(i int) *mcpv1.EventGrant {
	i -= len(s.events.GetSubscriptions())
	grants := s.lone()
	if i < 0 || i >= len(grants) {
		return nil
	}
	return grants[i]
}

// load refreshes subscriptions and shows a failure toast only on the first error after a success.
func (s *subscriptions) load() tea.Cmd {
	s.asked++
	at := s.asked
	return tui.Async(func() func() tea.Cmd {
		events, err := s.service.Events(s.kit.Env.Ctx, &mcpv1.EventsRequest{Profile: s.profile})
		return func() tea.Cmd {
			if at <= s.heard {
				return nil
			}
			s.heard = at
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

// act performs pause, resume, remove, or forget on a subscription.
func (s *subscriptions) act(sub *mcpv1.EventSubscription, action string) tea.Cmd {
	return s.send(&mcpv1.EventActionRequest{Profile: s.profile, Route: sub.GetRoute(), Action: action})
}

// send dispatches an event action request and refreshes the list.
func (s *subscriptions) send(request *mcpv1.EventActionRequest) tea.Cmd {
	s.hub.Busy("Saving...")
	return tui.Call(s.hub, func() (*mcpv1.EventActionResponse, error) {
		return s.service.EventAction(context.WithoutCancel(s.kit.Env.Ctx), request)
	}, func(response *mcpv1.EventActionResponse) tea.Cmd {
		s.asked++
		s.heard = s.asked
		s.err, s.loaded, s.events = nil, true, response.GetEvents()
		s.list.Refresh()
		return s.hub.Done(response.GetSaid())
	})
}

// stateOf returns styled subscription status text.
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

// facts formats detail lines for the selected subscription.
func (s *subscriptions) facts(sub *mcpv1.EventSubscription) []string {
	t := s.kit.Env.Theme
	// Sanitize untrusted instructions, arguments, and error text before display.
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
	// Server grant expiration renewed automatically before expiry.
	if at := sub.GetRefreshBefore(); at != nil {
		lines = append(lines, render.Dim(strs.Line("The server's grant expires "+strs.On(at.AsTime()))+", and icebath renews it before then.", t))
	}
	if n := sub.GetFailures(); n > 0 {
		lines = append(lines, render.Warm("Its last "+strconv.Itoa(int(n))+" runs failed in a row.", t))
	}
	if problem := plain(sub.GetProblem()); problem != "" {
		lines = append(lines, render.Bad(strs.Full(problem), t))
	}
	// Consecutive failed grant refresh attempts with exponential backoff.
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

// allowed formats detail lines for an unattached persistent grant.
func (s *subscriptions) allowed(grant *mcpv1.EventGrant) []string {
	t := s.kit.Env.Theme
	given := "This event is always allowed"
	if at := grant.GetApprovedAt(); at != nil {
		given += " " + strs.On(at.AsTime())
	}
	return []string{strs.Line(given) + ", with results delivered to " + plain(grant.GetDeliver()) + ".",
		render.Warm("No active subscription. The agent can subscribe again without asking.", t)}
}
