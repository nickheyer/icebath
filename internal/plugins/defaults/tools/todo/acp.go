package todo

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/config"
	todotools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/todo/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// registerAcp registers the ACP plan adapter for the todo tool.
func registerAcp(registry *acp.Registry) {
	registry.Register(plans{})
}

type plans struct{}

// Options returns nil because todo plans expose no session options.
func (plans) Options(*config.Config, *sessionsv1.Session) []acp.Option { return nil }

// Plan converts a todo_list tool result into ACP plan steps, marking cancelled items as done with a [cancelled] prefix.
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
