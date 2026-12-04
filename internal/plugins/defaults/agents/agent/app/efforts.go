package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Lines of the pane of the session's effort that say what sets it when neither the session's pick nor its start does: Reasoning by model,
// a subagent's task or a run. And that the model decides when no effort is sent
func effortNotes(h *agentv1.ChatResponse) []string {
	switch h.GetEffortFrom() {
	case "model":
		return []string{"Reasoning by model sets this for " + h.GetModel() + "."}
	case "subagent":
		return []string{"The subagent's task sets this."}
	case "run":
		return []string{"The run sets this for the reply running."}
	case "":
		return []string{"No effort is sent, so the model decides how much it thinks."}
	}
	return nil
}

// How hard the session's model thinks in every session of the profile, picked from the efforts that model has. While Reasoning by model
// holds an effort for the model the empty key lets go of it, and the model thinks as Reasoning effort says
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

// Sets how hard the session's model thinks in every session of the profile, kept in Reasoning by model, or with clear lets it think as
// Reasoning effort says
func (p *agentPage) setModelEffort(effort string, clear bool) (string, error) {
	response, err := p.d.agents.SetEffort(p.kit.Env.Ctx, &agentv1.SetEffortRequest{SessionId: p.chat, Effort: effort, Clear: clear,
		Profile: p.profile, ForModel: true})
	return response.GetSaid(), err
}
