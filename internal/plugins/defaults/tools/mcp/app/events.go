package app

import (
	"context"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the subscriptions to events of MCP servers
const eventsScreen = Screen + ".events"

// The page of the event subscriptions of one profile
type subscriptions struct {
	kit     *tui.Kit
	service mcpv1connect.McpServiceClient
	// Profile the page was opened on, the one in use when empty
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
		Intro:   s.intro,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			var rows [][]string
			for _, sub := range s.events.GetSubscriptions() {
				rows = append(rows, []string{sub.GetEvent() + " · " + sub.GetServer(), "", stateOf(sub, s.kit)})
			}
			for _, grant := range s.lone() {
				rows = append(rows, []string{grant.GetEvent() + " · " + grant.GetServer(), "", render.Warm("Allowed for good", s.kit.Env.Theme)})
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
			return tui.Waiting(s.loaded, s.err, "No subscriptions to events of MCP servers. The agent makes one with the subscribe_event tool of a "+
				"server whose settings turn events on.")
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
				l.Confirm(cards.Question{Text: "Remove the subscription to " + sub.GetEvent() + " of the " + sub.GetServer() + " server? Its runs stop " +
					"and the server is asked to end it.", Verb: "Remove", Deletes: true}, func() tea.Cmd { return s.act(sub, "remove") })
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

// Subscription of the row, nil for none
func (s *subscriptions) at(i int) *mcpv1.EventSubscription {
	subs := s.events.GetSubscriptions()
	if i < 0 || i >= len(subs) {
		return nil
	}
	return subs[i]
}

// What the person allowed for good that no subscription shows, such as an event whose subscription was removed since: the rows after
// those of the subscriptions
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

// Approval for good of the row that no subscription shows, nil for none
func (s *subscriptions) grantAt(i int) *mcpv1.EventGrant {
	i -= len(s.events.GetSubscriptions())
	grants := s.lone()
	if i < 0 || i >= len(grants) {
		return nil
	}
	return grants[i]
}

// First lines of the page: what the area is, and in the warm colour why servers can't deliver events now
func (s *subscriptions) intro() []string {
	lines := []string{"Runs the agent starts each time an MCP server tells of an event it was subscribed to."}
	if why := s.events.GetUnreachable(); why != "" {
		lines = append(lines, render.Warm(why, s.kit.Env.Theme))
	}
	return lines
}

// Reads the subscriptions again
func (s *subscriptions) load() tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		events, err := s.service.Events(s.kit.Env.Ctx, &mcpv1.EventsRequest{Profile: s.profile})
		return func() tea.Cmd {
			s.err, s.loaded = err, true
			if err == nil {
				s.events = events
			}
			s.list.Refresh()
			return nil
		}
	})
}

// Pauses, resumes, removes or asks again of the subscription, and shows the subscriptions it answers with
func (s *subscriptions) act(sub *mcpv1.EventSubscription, action string) tea.Cmd {
	return s.send(&mcpv1.EventActionRequest{Profile: s.profile, Route: sub.GetRoute(), Action: action})
}

// Sends the change of a subscription or of an approval for good, and shows the subscriptions it answers with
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

// State of a subscription in its words, in the colour of what it means
func stateOf(sub *mcpv1.EventSubscription, kit *tui.Kit) string {
	t := kit.Env.Theme
	switch sub.GetState() {
	case "Subscribed":
		return render.Good(sub.GetState(), t)
	case "Paused", "Waiting for the server":
		return render.Dim(sub.GetState(), t)
	}
	return render.Bad(sub.GetState(), t)
}

// What the list says of a subscription under the rows: what each run does, where its result goes, when it was made, its last delivery, the
// refreshes that fail with when the next is tried, and what is wrong
func (s *subscriptions) facts(sub *mcpv1.EventSubscription) []string {
	t := s.kit.Env.Theme
	lines := []string{"Each time, a run follows: " + strs.Full(strs.Filled(sub.GetInstructions(), "Summarize what happened.")),
		"Its results go to " + sub.GetDeliver() + ". Arguments: " + sub.GetArguments() + "."}
	if at := sub.GetCreated(); at != nil {
		lines = append(lines, strs.Line("The agent subscribed "+render.On(at.AsTime()))+".")
	}
	if at := sub.GetLastDelivery(); at != nil {
		lines = append(lines, strs.Line("Last delivered "+render.On(at.AsTime()))+", "+strs.Count(int(sub.GetDeliveries()), "delivery")+" in all.")
	} else {
		lines = append(lines, "Nothing delivered yet.")
	}
	// A grant the server gives for a time, which the refresh loop renews before it runs out
	if at := sub.GetRefreshBefore(); at != nil {
		lines = append(lines, render.Dim(strs.Line("The server's grant of it runs out "+render.On(at.AsTime()))+", and icebath renews it before then.", t))
	}
	if n := sub.GetFailures(); n > 0 {
		lines = append(lines, render.Warm("Its last "+strconv.Itoa(int(n))+" runs failed in a row.", t))
	}
	if problem := strings.TrimSpace(sub.GetProblem()); problem != "" {
		lines = append(lines, render.Bad(strs.Full(problem), t))
	}
	// Refreshes of the server's grant that failed in a row, which go on at longer and longer waits
	if n := sub.GetTries(); n > 0 {
		tried := "Its last refresh failed"
		if n > 1 {
			tried = "Its last " + strconv.Itoa(int(n)) + " refreshes failed in a row"
		}
		if at := sub.GetRetryAt(); at != nil {
			tried += ", and icebath tries again " + render.On(at.AsTime())
		}
		lines = append(lines, render.Warm(strs.Line(tried)+".", t))
	}
	if sub.GetGranted() {
		lines = append(lines, render.Dim("You allowed this event for good, so the agent subscribes to it again without asking.", t))
	}
	return lines
}

// What the list says of an approval for good no subscription shows: when it was given, where the results of the runs would go, and that
// the agent subscribes again without asking
func (s *subscriptions) allowed(grant *mcpv1.EventGrant) []string {
	t := s.kit.Env.Theme
	given := "You allowed the agent to subscribe to this event for good"
	if at := grant.GetApprovedAt(); at != nil {
		given += " " + render.On(at.AsTime())
	}
	return []string{strs.Line(given) + ", its results going to " + grant.GetDeliver() + ".",
		render.Warm("No subscription to it runs now, and the agent subscribes to it again without asking you.", t)}
}
