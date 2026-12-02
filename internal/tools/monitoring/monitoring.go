package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Kinds of event of tool search
const (
	searched = "icebath.tools.searched"
	bridged  = "icebath.tools.bridged"
)

// How much of what tool search was asked it answered: every query or tool, some, or none
var answered = []string{"all", "some", "none"}

type measures struct{}

// What tool search measures and tells of: each search the agent runs and how many of its queries found tools, each tool_call and how many
// of the tools it named ran, told by the tools host through the function handed to it here as they happen
func Register(host *monitoring.Monitoring, tl *tools.Tools) {
	host.Register(measures{})
	tl.Telling(func(told tools.Told) {
		name := searched
		if told.Tool == tools.CallTool {
			name = bridged
		}
		share := "some"
		switch told.Unanswered {
		case 0:
			share = "all"
		case told.Asked:
			share = "none"
		}
		host.Tell(monitoring.Event{Name: name, Labels: map[string]string{"answered": share},
			Values: map[string]float64{"asked": float64(told.Asked), "unanswered": float64(told.Unanswered)}})
	})
}

func (measures) Metrics() []monitoring.Metric {
	by := []monitoring.Label{{Name: "answered", Values: answered}}
	return []monitoring.Metric{
		{Name: "icebath.tools.searches", About: "Searches the agent ran for the tools tool search finds, by how many of their queries found some",
			Unit: "{search}", Kind: monitoring.Counter, Labels: by, From: searched},
		{Name: "icebath.tools.bridged", About: "Calls the agent made of tools tool search finds, by how many of the tools named ran",
			Unit: "{call}", Kind: monitoring.Counter, Labels: by, From: bridged},
	}
}

func (measures) Happenings() []monitoring.Happening {
	by := []monitoring.Label{{Name: "answered", Values: answered}}
	return []monitoring.Happening{
		{Name: searched, About: "The agent searched for tools that tool search finds", Severity: monitoring.Info, Labels: by,
			Values: []string{"asked", "unanswered"}},
		{Name: bridged, About: "The agent called tools that tool search finds", Severity: monitoring.Info, Labels: by,
			Values: []string{"asked", "unanswered"}},
	}
}
