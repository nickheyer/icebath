package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// effortNotes returns detail lines explaining the active reasoning effort source.
func effortNotes(h *agentv1.ChatResponse) []string {
	switch h.GetEffortFrom() {
	case "model":
		return []string{"Set by Reasoning by model for " + safeLine(h.GetModel()) + "."}
	case "subagent":
		return []string{"Set by the subagent task."}
	case "run":
		return []string{"Set by the active run."}
	case "":
		return []string{"No effort level is sent, so the model uses its default."}
	}
	return nil
}

// chooseModelEffort opens a picker for the profile's per-model reasoning effort override.
func (p *agentPage) chooseModelEffort() tea.Cmd {
	h := p.held
	ask := tui.Ask{Profile: p.profile}
	if h.GetModelEffort() != "" {
		ask.Empty = func() tea.Cmd { return p.keep(func() (string, error) { return p.setModelEffort("", true) }) }
	}
	return p.d.chooseEffort(p.kit, p.hub, ask, h.GetProvider(), h.GetModel(), h.GetModel(), h.GetModelEffort(), func(effort string) tea.Cmd {
		return p.keep(func() (string, error) { return p.setModelEffort(effort, false) })
	})
}

// setModelEffort updates or clears the profile's per-model reasoning effort setting.
func (p *agentPage) setModelEffort(effort string, clear bool) (string, error) {
	response, err := p.d.agents.SetEffort(p.kit.Env.Ctx, &agentv1.SetEffortRequest{SessionId: p.chat, Effort: effort, Clear: clear,
		Profile: p.profile, ForModel: true})
	return response.GetSaid(), err
}
