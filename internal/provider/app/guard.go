package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Guard confirmation choice identifiers.
const (
	useOnce   = "once"
	useAlways = "always"
	useOther  = "other"
)

// guard validates a selected model against server guards before passing values to hand.
// Unattended settings require permanent confirmation, while interactive sessions allow one-time or permanent approval.
func (p *picker) guard(row *offer, values map[string]string, hand func(values map[string]string) tea.Cmd) tea.Cmd {
	if row == nil || row.provider == nil || strings.TrimSpace(row.model) == "" {
		return hand(values)
	}
	request := &providerv1.GuardRequest{Provider: row.provider.GetName(), Model: row.model, Profile: p.ask.Profile}
	if p.ask.Key == "" && p.alone == "" {
		request.From = value(p.ask, providerconfig.AskFrom, providerconfig.AskFrom)
		request.Held, _ = strconv.ParseInt(value(p.ask, providerconfig.AskHeld, providerconfig.AskHeld), 10, 64)
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Guard(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			switch {
			case err != nil || len(response.GetWarnings()) == 0:
				// Proceed if the guard check fails or emits no warnings; guards re-check when applied.
				return hand(values)
				return hand(values)
			case response.GetNever():
				return p.hub.Fail(response.GetText())
			}
			return p.affirm(row, values, response, hand)
		}
	})
}

// affirm prompts the user to confirm a guarded model once, always, or pick another model.
func (p *picker) affirm(row *offer, values map[string]string, response *providerv1.GuardResponse, hand func(values map[string]string) tea.Cmd) tea.Cmd {
	intro := strings.Split(response.GetText(), "\n\n")
	var choices []tui.Choice
	if p.ask.Key == "" && p.alone == "" {
		choices = append(choices, tui.Choice{ID: useOnce, Title: "Use once"})
	}
	if p.ask.Key != "" || p.alone != "" || response.GetLasting() {
		choices = append(choices, tui.Choice{ID: useAlways, Title: "Always use"})
	}
	choices = append(choices, tui.Choice{ID: useOther, Title: "Choose another model"})
	return p.kit.PickFrom(p.hub, response.GetTitle(), intro, "choose", choices, "", func(choice tui.Choice) tea.Cmd {
		confirmed := func() map[string]string {
			out := make(map[string]string, len(values)+1)
			for key, value := range values {
				out[key] = value
			}
			out[providerconfig.AskConfirmed] = quoted(response.GetToken())
			return out
		}
		switch choice.ID {
		case useOnce:
			return hand(confirmed())
		case useAlways:
			provider, model := row.provider.GetName(), row.model
			return tui.Async(func() func() tea.Cmd {
				_, err := p.service.Allow(p.kit.Env.Ctx, &providerv1.AllowRequest{Provider: provider, Model: model, Profile: p.ask.Profile})
				return func() tea.Cmd {
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					return hand(confirmed())
				}
			})
		}
		return nil
	})
}
