package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Tool search monitoring event names.
const (
	searched = "icebath.tools.searched"
	bridged  = "icebath.tools.bridged"
)

// Label values indicating how many queries or tool calls succeeded.
var answered = []string{"all", "some", "none"}

type measures struct{}

// Register registers tool search metrics and subscribes to tool-search and bridge events.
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
		{Name: "icebath.tools.searches", About: "Tool search invocations, labeled by whether all, some, or no queries matched",
			Unit: "{search}", Kind: monitoring.Counter, Labels: by, From: searched},
		{Name: "icebath.tools.bridged", About: "Bridge tool calls to deferred tools, labeled by whether all, some, or none ran",
			Unit: "{call}", Kind: monitoring.Counter, Labels: by, From: bridged},
	}
}

func (measures) Happenings() []monitoring.Happening {
	by := []monitoring.Label{{Name: "answered", Values: answered}}
	return []monitoring.Happening{
		{Name: searched, About: "Agent searched for deferred tools", Severity: monitoring.Info, Labels: by,
			Values: []string{"asked", "unanswered"}},
		{Name: bridged, About: "Agent invoked deferred tools via bridge", Severity: monitoring.Info, Labels: by,
			Values: []string{"asked", "unanswered"}},
	}
}
