package app

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// eventChoices returns the events as choices under their headings, in the event list order with unknown events last, and shows each
// description beside its event. When nothing in this icebath fires an event, its description says that too, because a hook on that event
// never runs.
func (p *page) eventChoices(names []string) []tui.Choice {
	names = slices.Clone(names)
	slices.SortStableFunc(names, func(a, b string) int { return shellconfig.Place(a) - shellconfig.Place(b) })
	choices := make([]tui.Choice, len(names))
	for i, name := range names {
		point := shellconfig.PointOf(name)
		choices[i] = tui.Choice{ID: name, Title: point.Title, Detail: point.About, Group: point.Group}
		if described := p.point(name); described != nil && len(described.GetSites()) == 0 {
			choices[i].Detail += ", but nothing in this icebath fires it"
		}
	}
	return choices
}

// addHook adds a hook in two steps with one question each: when the hook runs, picked from the events under their headings, then its
// command. Nothing is kept until the last step succeeds. The hook is then allowed, since the user who adds it agrees to it, the page
// focuses it, and the note says what was made.
func (p *page) addHook() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a hook")
	return f.Pick("When it runs.", p.eventChoices(p.listing.GetEvents()), "", func(choice tui.Choice) tea.Cmd {
		command := cards.Field{ID: "command", Label: "Command", Path: cards.PathFile, Check: required("Give the command that runs."),
			Help: "The command receives the event as JSON on standard input."}
		return f.Ask("", []cards.Field{command}, "Add", func(values map[string]string) tea.Cmd {
			typed := strings.TrimSpace(values["command"])
			send := func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
				return p.service.Add(ctx, &hooksv1.AddRequest{Profile: p.profile, Event: choice.ID, Command: typed, Allow: true})
			}
			return p.change(send, func(*hooksv1.ChangeResponse) tea.Cmd {
				// The page focuses the new hook once it is back and loaded again
				p.focus = hookOf + choice.ID + " " + typed
				return tea.Batch(f.End(), p.load())
			})
		})
	})
}

// required returns a check for a field that must not be blank. The check returns the given message for a blank field and an empty
// string otherwise.
func required(why string) func(string) string {
	return func(typed string) string {
		if strings.TrimSpace(typed) == "" {
			return why
		}
		return ""
	}
}

// web checks a typed web address and returns what is wrong with it. It returns an empty string for an address with text after https://
// or http://, and for text with a ${NAME} reference, since the server checks the value behind the reference.
func web(typed string) string {
	typed = strings.ToLower(strings.TrimSpace(typed))
	if config.Referencing(typed) {
		return ""
	}
	if !strings.HasPrefix(typed, "https://") && !strings.HasPrefix(typed, "http://") || len(typed) <= len("https://") {
		return "Write a web address that starts with https:// or http://."
	}
	return ""
}

// addWebhook adds a webhook in two steps: its address, then the events it posts, ticked from the events under their headings. Nothing is
// kept until the last step succeeds. The page then focuses the webhook and the note says what was made. Going back keeps what was typed
// and ticked.
func (p *page) addWebhook() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a webhook")
	address := cards.Field{ID: "url", Label: "Address", Check: web,
		Help: "An address that holds a key can be ${NAME} of a variable that holds it."}
	ticked := map[string]bool{}
	return f.Ask("", []cards.Field{address}, "Next", func(values map[string]string) tea.Cmd {
		url := strings.TrimSpace(values["url"])
		return f.Show(p.eventTicks(ticked, func(events []string) tea.Cmd {
			if len(events) == 0 {
				return p.hub.Fail("Tick at least one event to post.")
			}
			p.hub.Busy("Saving...")
			return tui.Call(p.hub, func() (*hooksv1.ChangeResponse, error) {
				return p.service.AddWebhook(p.kit.Env.Ctx, &hooksv1.AddWebhookRequest{Profile: p.profile, Url: url, Events: events})
			}, func(response *hooksv1.ChangeResponse) tea.Cmd {
				p.listing = response.GetHooks()
				p.focus = webhookOf + response.GetKey()
				return tea.Batch(f.End(), p.hub.Done(response.GetSaid()), p.options.Load(nil), p.load())
			})
		}))
	})
}

// eventTicks builds the flow step that ticks the events to post, under their headings. Enter ticks or unticks the focused event. The last
// row adds the ticked events, and the add button does the same from any row.
func (p *page) eventTicks(ticked map[string]bool, add func(events []string) tea.Cmd) *cards.List {
	t := p.kit.Env.Theme
	choices := p.eventChoices(p.listing.GetPoints())
	chosen := func() []string {
		var out []string
		for _, choice := range choices {
			if ticked[choice.ID] {
				out = append(out, choice.ID)
			}
		}
		return out
	}
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Add a webhook",
		Key:     Screen + ":ticks",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"The events posted to the address."} },
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(choices), len(choices)+1)
			for i, choice := range choices {
				box := "[ ]"
				if ticked[choice.ID] {
					box = "[x]"
				}
				rows[i] = []string{box, choice.Title, ""}
			}
			return append(rows, []string{"", "Add the webhook", render.Dim(strs.Count(len(chosen()), "event")+" ticked", t)})
		},
		Group: func(i int) string {
			if i < len(choices) {
				return choices[i].Group
			}
			return ""
		},
		Detail: func(i int) []string {
			if i >= len(choices) {
				return nil
			}
			return []string{choices[i].Detail + "."}
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i >= len(choices):
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			case ticked[choices[i].ID]:
				return []wm.Hint{{Action: "hub.use", Label: "untick"}, {Action: "hub.add", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "tick"}, {Action: "hub.add", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(choices) {
					return add(chosen())
				}
				ticked[choices[i].ID] = !ticked[choices[i].ID]
				l.Refresh()
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return add(chosen()) },
		},
	})
	list.ToggleDetail()
	return list
}
