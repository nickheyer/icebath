package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// entry is one row on a webhook page: a webhook field shown as an option, or an action on the webhook
type entry struct {
	setting *configv1.Setting
	act     *act
}

// webhookPage opens a webhook's page over the area's page, with the webhook's state on the frame. Its rows edit the address, events, name,
// tool pattern, time limit and secret with its variable in the same way as Settings, and the tool pattern only shows while one of the
// events is about a tool. The last rows test and remove the webhook.
func (p *page) webhookPage(key string) tea.Cmd {
	t := p.kit.Env.Theme
	var lines []entry
	var view *cards.List
	title := key
	if webhook := p.webhook(key); webhook != nil {
		title = webhook.GetLabel()
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Terminal,
		Key:     Screen + ":webhook:" + key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Status: func() string {
			if webhook := p.webhook(key); webhook != nil {
				return webhook.GetState()
			}
			return ""
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			lines = p.webhookLines(key)
			cells := make([][]string, len(lines))
			for i, e := range lines {
				if e.setting != nil {
					cells[i] = p.options.Cells(e.setting)
					continue
				}
				cells[i] = []string{e.act.title, "", ""}
			}
			return cells
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(lines) {
				return nil
			}
			if e := lines[i]; e.setting != nil {
				return p.options.Detail(e.setting)
			}
			return []string{lines[i].act.about}
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(lines) {
				return nil
			}
			return p.options.Facts(lines[i].setting)
		},
		Empty: func() string { return "Webhook not found: " + title },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(lines) {
				return nil
			}
			if e := lines[i]; e.setting != nil {
				return p.options.Hints(e.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: lines[i].act.verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if e := lines[i]; e.setting != nil {
					return p.options.Change(e.setting)
				}
				return lines[i].act.run(l)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if e := lines[i]; e.setting != nil {
					return p.options.Reset(l, e.setting)
				}
				return nil
			},
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.load() },
	})
	view.ToggleDetail()
	p.options.Watch(view)
	p.views.Add(view)
	return p.hub.Push(view)
}

// webhookLines returns the current rows on a webhook page: the webhook fields as options, with the tool pattern only while one of the
// webhook events is about a tool, then the Test and Remove actions. It returns nil when no webhook has the key.
func (p *page) webhookLines(key string) []entry {
	webhook := p.webhook(key)
	if webhook == nil {
		return nil
	}
	var out []entry
	everyday, advanced := p.options.Entry(shellconfig.Outbound, key)
	for _, setting := range append(everyday, advanced...) {
		if strings.HasSuffix(setting.GetKey(), "."+shellconfig.Matcher) && !webhook.GetTool() {
			continue
		}
		out = append(out, entry{setting: setting})
	}
	return append(out,
		entry{act: &act{title: "Test", about: "Posts a sample event to the webhook address now, signed like a real post, and shows how the address answered.",
			verb: "test", run: func(*cards.List) tea.Cmd { return p.testWebhook(key) }}},
		entry{act: &act{title: "Remove", about: "Removes the webhook from icebath. The address stops receiving events about what the agent does.", verb: "remove",
			run: func(l *cards.List) tea.Cmd { return p.removeWebhook(l, p.webhook(key)) }}})
}

// testWebhook posts a sample event to the webhook address and shows how the address answered
func (p *page) testWebhook(key string) tea.Cmd {
	webhook := p.webhook(key)
	if webhook == nil {
		return nil
	}
	p.hub.Busy("Posting a sample to " + webhook.GetUrl() + "...")
	return tui.Call(p.hub, func() (*hooksv1.TestWebhookResponse, error) {
		return p.service.TestWebhook(p.kit.Env.Ctx, &hooksv1.TestWebhookRequest{Profile: p.profile, Key: key})
	}, func(response *hooksv1.TestWebhookResponse) tea.Cmd {
		if !response.GetOk() {
			return p.hub.Fail(response.GetSaid())
		}
		return p.hub.Done(response.GetSaid())
	})
}
