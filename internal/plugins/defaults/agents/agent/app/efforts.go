package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Where the effort of the chat comes from, after the effort on its row: Reasoning by model, or the profile's Reasoning effort; nothing for
// the chat's own, which the row marks, and for the model's own default
func effortFrom(h *agentv1.ChatResponse) string {
	switch h.GetEffortFrom() {
	case "model":
		return ", for this model"
	case "profile":
		return ", as new chats"
	case "subagent":
		return ", the subagent's own"
	}
	return ""
}

// How hard the chat's model thinks in every chat of the profile, picked from the efforts that model has, the profile's Reasoning effort
// first
func (p *agentPage) chooseModelEffort() tea.Cmd {
	h := p.held
	first := []tui.Choice{{Title: "As Reasoning effort says"}}
	return p.d.chooseEffort(p.kit, p.hub, p.profile, h.GetProvider(), h.GetModel(), h.GetModel(), first, h.GetModelEffort(),
		func(effort string) tea.Cmd {
			return p.keep(func() (string, error) { return p.setModelEffort(effort, effort == "") })
		})
}

// Sets how hard the chat's model thinks in every chat of the profile, as Reasoning by model keeps it, or with clear lets it think as
// Reasoning effort says
func (p *agentPage) setModelEffort(effort string, clear bool) (string, error) {
	response, err := p.d.agents.SetEffort(p.kit.Env.Ctx, &agentv1.SetEffortRequest{SessionId: p.chat, Effort: effort, Clear: clear,
		Profile: p.profile, ForModel: true})
	return response.GetSaid(), err
}
