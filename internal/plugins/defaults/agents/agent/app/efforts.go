package app

import (
	tea "charm.land/bubbletea/v2"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// effortNotes returns the lines for the session effort pane that explain what sets the effort when neither the session pick nor the
// session start sets it: Reasoning by model, a subagent task or a run. When no effort is sent, the line says that the model decides
func effortNotes(h *agentv1.ChatResponse) []string {
	switch h.GetEffortFrom() {
	case "model":
		return []string{"Reasoning by model sets this for " + safeLine(h.GetModel()) + "."}
	case "subagent":
		return []string{"The subagent's task sets this."}
	case "run":
		return []string{"The run sets this for the reply running."}
	case "":
		return []string{"No effort is sent, so the model decides how much it thinks."}
	}
	return nil
}

// chooseModelEffort opens a picker for how hard the session model thinks in all sessions in the profile, with the efforts that this model
// offers. While Reasoning by model has an effort for this model, the empty choice clears that entry, and the model then uses the Reasoning
// effort setting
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

// setModelEffort sets how hard the session model thinks in all sessions in the profile and saves the effort in Reasoning by model. With
// clear, it removes that entry, and the model then uses the Reasoning effort setting. It returns the message from the server
func (p *agentPage) setModelEffort(effort string, clear bool) (string, error) {
	response, err := p.d.agents.SetEffort(p.kit.Env.Ctx, &agentv1.SetEffortRequest{SessionId: p.chat, Effort: effort, Clear: clear,
		Profile: p.profile, ForModel: true})
	return response.GetSaid(), err
}
