package server

import (
	"maps"
	"strings"
)

// delegateTool is the name of the tool that starts subagents.
const delegateTool = "delegate_task"

// restrictionLead opens the description line that lists the tools a subagent cannot call.
const restrictionLead = "- Children cannot call "

// fitDelegate trims the line of the delegate_task description that lists the tools subagents cannot call to the tools the session
// is offered itself, so the description never names a tool the model has not seen. The line goes when none of them is offered. The
// served schema is shared, so a fitted one is a copy.
func fitDelegate(schema map[string]any, carries func(name string) bool) map[string]any {
	text, _ := schema["description"].(string)
	at := strings.Index(text, restrictionLead)
	if at < 0 {
		return schema
	}
	end := strings.Index(text[at:], ".\n")
	if end < 0 {
		return schema
	}
	end += at
	listed := strings.NewReplacer(", or ", ",", " or ", ",", ", ", ",").Replace(text[at+len(restrictionLead) : end])
	var kept []string
	for name := range strings.SplitSeq(listed, ",") {
		// The tool that carries this description is offered by definition.
		if name = strings.TrimSpace(name); name != "" && (name == delegateTool || carries(name)) {
			kept = append(kept, name)
		}
	}
	line := ""
	switch len(kept) {
	case 0:
	case 1:
		line = restrictionLead + kept[0] + ".\n"
	case 2:
		line = restrictionLead + kept[0] + " or " + kept[1] + ".\n"
	default:
		line = restrictionLead + strings.Join(kept[:len(kept)-1], ", ") + ", or " + kept[len(kept)-1] + ".\n"
	}
	fitted := text[:at] + line + text[end+len(".\n"):]
	if fitted == text {
		return schema
	}
	out := maps.Clone(schema)
	out["description"] = fitted
	return out
}
