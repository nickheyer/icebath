package server

import (
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Battery reports the battery of the machine this server runs on, for a client on another machine that shows it. A machine without a
// readable battery answers unavailable instead of failing.
func (a *Agent) Battery() *agentv1.BatteryResponse {
	read, has := proc.ReadBattery()
	if !has {
		return &agentv1.BatteryResponse{Category: read.Category()}
	}
	return &agentv1.BatteryResponse{Available: true, Percent: int32(max(read.Percent, 0)), Plugged: read.Plugged, Charging: read.Charging,
		Saver: read.Saver, SecondsLeft: int64(read.Left.Seconds()), Category: read.Category()}
}
