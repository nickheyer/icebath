package todo

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/config"
	todotools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/todo/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The list of things to do the agent keeps is the plan a code editor shows beside the session, told again each time a call of the tool
// gives the list back
func registerAcp(registry *acp.Registry) {
	registry.Register(plans{})
}

type plans struct{}

// The list brings nothing a user sets on a session
func (plans) Options(*config.Config, *sessionsv1.Session) []acp.Option { return nil }

// The steps of the list a call of the tool gave back, in its order: a step that was given up is told as done and marked so, as a plan
// has no step of that kind
func (plans) Plan(result *sessionsv1.Message) ([]acp.Step, bool) {
	if result.GetToolName() != todotools.Name || result.GetFailed() {
		return nil, false
	}
	var list todotools.Result
	if json.Unmarshal([]byte(result.GetText()), &list) != nil || list.Todos == nil {
		return nil, false
	}
	steps := []acp.Step{}
	for _, item := range list.Todos {
		step := acp.Step{Text: cmp.Or(strings.TrimSpace(item.Content), item.ID)}
		switch item.Status {
		case "in_progress":
			step.Doing = true
		case "completed":
			step.Done = true
		case "cancelled":
			step.Text, step.Done = "[cancelled] "+step.Text, true
		}
		steps = append(steps, step)
	}
	return steps, true
}
