package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/network"
	networkconfig "github.com/nickheyer/icebath/v2/internal/network/config"
	"github.com/nickheyer/icebath/v2/internal/status"
)

type report struct {
	network *network.Network
}

// How the connections of icebath are made
func Register(host *status.Status, n *network.Network) {
	host.Register(report{network: n})
}

// Which family of addresses connections try first, in the full report, and what sets it
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	row := status.Row{Label: "Connections", Value: "As this computer orders the addresses of a host"}
	if r.network.IPv4() {
		row.Value = "IPv4 first, as Prefer IPv4 says"
		row.Notes = []string{"Node.js and the programs on it, and ssh, which icebath starts, try IPv4 first too."}
	}
	if _, set := ask.Config.LookupEnv(networkconfig.ForceIPv4Variable); set {
		row.Notes = append(row.Notes, networkconfig.ForceIPv4Variable+" sets it, over the settings.")
	}
	return []status.Section{{Name: status.Computer, Rows: []status.Row{row}}}
}
