package status

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	relayserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	relay *relayserver.Relay
}

func Register(registry *status.Registry, relay *relayserver.Relay) {
	registry.Register(report{relay: relay})
}

// Sections returns status rows for the relay when enabled in the active profile.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	standing := r.relay.Standing(cfg)
	if !standing.On {
		return nil
	}
	row := status.Row{Label: "Relay", Value: "Listening at http://" + standing.Address + "/v1", Mark: status.Good, Notes: []string{relayconfig.Notice}}
	if !standing.Listening {
		row.Value, row.Mark = "Enabled, not listening", status.Bad
		row.Notes = append([]string{strs.Full(standing.Problem)}, row.Notes...)
	}
	if ask.Depth != status.Brief {
		clients, err := r.relay.Clients(cfg)
		if err != nil {
			row.Rows = append(row.Rows, status.Row{Label: "Clients", Value: "Not read", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}})
		}
		for _, client := range clients {
			value := fmt.Sprintf("%s, %s in, %s out", strs.Count(int(client.Used.Requests), "request"),
				strs.Count(int(client.Used.Input+client.Used.CacheRead), "token"), strs.Count(int(client.Used.Output), "token"))
			if client.Used.Cost > 0 {
				value += fmt.Sprintf(", $%.2f", client.Used.Cost)
			}
			row.Rows = append(row.Rows, status.Row{Label: client.Name, Value: value})
		}
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}

// Logs returns the relay log file if it exists.
func (r report) Logs(cfg *config.Config) []status.Log {
	path := relayserver.LogPath(cfg)
	if !fsx.IsFile(path) {
		return nil
	}
	return []status.Log{{Title: "Relay", Path: path}}
}
