package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Choices of the confirmation of a model the guards warn of
const (
	useOnce   = "once"
	useAlways = "always"
	useOther  = "other"
)

// Asks the guards of the models host about the model of the row before the pick is handed on, and hands it on as the person answers:
// at once when nothing is said, never when the settings never allow the model, else once the person went ahead, with the token of their
// confirmation under AskConfirmed. A model picked for a setting is used later where nobody may be asked, so going ahead has the guards
// stop asking about it; a model picked for a chat is asked about this time, or for good
func (p *picker) guard(row *offer, values map[string]string, hand func(values map[string]string) tea.Cmd) tea.Cmd {
	if row == nil || row.provider == nil || strings.TrimSpace(row.model) == "" {
		return hand(values)
	}
	request := &providerv1.GuardRequest{Provider: row.provider.GetName(), Model: row.model, Profile: p.ask.Profile}
	if p.ask.Key == "" {
		request.From = value(p.ask, providerconfig.AskFrom, providerconfig.AskFrom)
		request.Held, _ = strconv.ParseInt(value(p.ask, providerconfig.AskHeld, providerconfig.AskHeld), 10, 64)
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.Guard(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			switch {
			case err != nil || len(response.GetWarnings()) == 0:
				// What could not be asked is asked again where the pick takes effect
				return hand(values)
			case response.GetNever():
				return p.hub.Fail(response.GetText())
			}
			return p.affirm(row, values, response, hand)
		}
	})
}

// The confirmation of a model the guards warn of: what they say, and the ways on
func (p *picker) affirm(row *offer, values map[string]string, response *providerv1.GuardResponse, hand func(values map[string]string) tea.Cmd) tea.Cmd {
	intro := strings.Split(response.GetText(), "\n\n")
	var choices []tui.Choice
	if p.ask.Key != "" {
		choices = append(choices, tui.Choice{ID: useAlways, Title: "Use it",
			Detail: "Kept for this setting, and icebath stops asking about it, as it is used where nobody may be asked"})
	} else {
		choices = append(choices, tui.Choice{ID: useOnce, Title: "Use it this time", Detail: "Asked again the next time it is picked"})
		if response.GetLasting() {
			choices = append(choices, tui.Choice{ID: useAlways, Title: "Use it, stop asking", Detail: "Models not asked about keeps it"})
		}
	}
	choices = append(choices, tui.Choice{ID: useOther, Title: "Choose another", Detail: "Back to the models"})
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
						return p.hub.Fail(tui.Reason(err))
					}
					return hand(confirmed())
				}
			})
		}
		return nil
	})
}
