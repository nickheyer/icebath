package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/network"
	networkconfig "github.com/lotekrelay/icebath/v2/internal/network/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct {
	network *network.Network
}

// Register adds network status rows.
func Register(host *status.Status, n *network.Network) {
	host.Register(report{network: n})
}

// Sections reports the active address-family preference and environment overrides.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	row := status.Row{Label: "Connections", Value: "System address order"}
	if r.network.IPv4() {
		row.Value = "IPv4 first (Prefer IPv4 enabled)"
		row.Notes = []string{"Subprocesses launched by icebath (Node.js tools and ssh) also prefer IPv4."}
	}
	if _, set := ask.Config.LookupEnv(networkconfig.ForceIPv4Variable); set {
		row.Notes = append(row.Notes, "Overridden by environment variable "+networkconfig.ForceIPv4Variable+".")
	}
	return []status.Section{{Name: status.Computer, Rows: []status.Row{row}}}
}
