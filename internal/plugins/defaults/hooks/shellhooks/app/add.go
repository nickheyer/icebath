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

// eventChoices sorts events into display order and annotates any that nothing in this build fires.
func (p *page) eventChoices(names []string) []tui.Choice {
	names = slices.Clone(names)
	slices.SortStableFunc(names, func(a, b string) int { return shellconfig.Place(a) - shellconfig.Place(b) })
	choices := make([]tui.Choice, len(names))
	for i, name := range names {
		point := shellconfig.PointOf(name)
		choices[i] = tui.Choice{ID: name, Title: point.Title, Detail: point.About, Group: point.Group}
		if described := p.point(name); described != nil && len(described.GetSites()) == 0 {
			choices[i].Detail += ", but nothing in this build fires it"
		}
	}
	return choices
}

// addHook walks the user through choosing an event and command, then saves and approves the hook.
func (p *page) addHook() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a hook")
	return f.Pick("When should it run?", p.eventChoices(p.listing.GetEvents()), "", func(choice tui.Choice) tea.Cmd {
		command := cards.Field{ID: "command", Label: "Command", Path: cards.PathFile, Check: required("Enter the command to run."),
			Help: "The command receives the event as JSON on standard input."}
		return f.Ask("", []cards.Field{command}, "Add", func(values map[string]string) tea.Cmd {
			typed := strings.TrimSpace(values["command"])
			send := func(ctx context.Context) (*hooksv1.ChangeResponse, error) {
				return p.service.Add(ctx, &hooksv1.AddRequest{Profile: p.profile, Event: choice.ID, Command: typed, Allow: true})
			}
			return p.change(send, func(*hooksv1.ChangeResponse) tea.Cmd {
				// Focus the new hook once the list reloads.
				p.focus = hookOf + choice.ID + " " + typed
				return tea.Batch(f.End(), p.load())
			})
		})
	})
}

// required returns a validator ensuring the field is non-empty.
func required(why string) func(string) string {
	return func(typed string) string {
		if strings.TrimSpace(typed) == "" {
			return why
		}
		return ""
	}
}

// web validates an HTTP(S) URL or a ${NAME} environment reference.
func web(typed string) string {
	typed = strings.ToLower(strings.TrimSpace(typed))
	if config.Referencing(typed) {
		return ""
	}
	if !strings.HasPrefix(typed, "https://") && !strings.HasPrefix(typed, "http://") || len(typed) <= len("https://") {
		return "Enter a URL starting with https:// or http://."
	}
	return ""
}

// addWebhook walks the user through entering a URL and selecting events, then saves the webhook.
func (p *page) addWebhook() tea.Cmd {
	f := p.kit.Flow(p.hub, "Add a webhook")
	address := cards.Field{ID: "url", Label: "Address", Check: web,
		Help: "Use ${NAME} to reference an environment variable holding a secret token."}
	ticked := map[string]bool{}
	return f.Ask("", []cards.Field{address}, "Next", func(values map[string]string) tea.Cmd {
		url := strings.TrimSpace(values["url"])
		return f.Show(p.eventTicks(ticked, func(events []string) tea.Cmd {
			if len(events) == 0 {
				return p.hub.Fail("Select at least one event to post.")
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

// eventTicks builds the checklist step for selecting webhook events.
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
		Intro:   func() []string { return []string{"Events posted to this URL."} },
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
			return append(rows, []string{"", "Save webhook", render.Dim(strs.Count(len(chosen()), "event")+" selected", t)})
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
				return []wm.Hint{{Action: "hub.use", Label: "uncheck"}, {Action: "hub.add", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "check"}, {Action: "hub.add", Label: "add"}}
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
