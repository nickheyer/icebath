package report

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// reading contributes the lifecycle state, chat app connections, and report delivery to health, and the report row to /system.
type reading struct {
	config   *config.Config
	reporter *Reporter
	server   *server.Server
	gateway  *gateway.Gateway
	// Profiles narrowing the chat app connections an isolated server reports to its launch profile
	profiles *profile.Profiles
}

// Register adds the status report reader to su and returns the reporter, which the runner runs as a service.
func Register(su *status.Status, cfg *config.Config, srv *server.Server, gw *gateway.Gateway, pr *profile.Profiles) *Reporter {
	rp := New(cfg, su)
	su.Register(reading{config: cfg, reporter: rp, server: srv, gateway: gw, profiles: pr})
	return rp
}

// Health fills the lifecycle state, the chat app connections this process manages (only the launch profile's on an isolated server),
// and report delivery.
func (r reading) Health(_ context.Context, health *status.Health) {
	switch at, _ := r.server.Serving(); {
	case r.reporter.Stopping():
		health.State = status.Draining
	case at != "" || r.reporter.Running():
		health.State = status.Serving
	default:
		health.State = status.Starting
	}
	own := r.config.Profile()
	for _, profile := range r.profiles.Scoped(r.config.Profiles()) {
		for _, app := range r.gateway.Statuses(profile) {
			if !app.Here || !app.Wanted || app.State == "" {
				continue
			}
			key := app.Platform.Name
			if profile != own {
				key = profile + ":" + key
			}
			health.Platforms[key] = platform(app)
		}
	}
	health.Delivery = r.reporter.Delivery()
}

// platform converts a chat app connection status into its health entry.
func platform(app gateway.Status) status.Platform {
	out := status.Platform{Updated: app.Since, Attention: app.Needs != "" || app.Remedy != nil || app.Note != ""}
	switch app.State {
	case gateway.Connected:
		out.State = "connected"
	case gateway.Connecting:
		out.State = "connecting"
	case gateway.Failed:
		out.State, out.Retrying, out.Problem = "retrying", app.Since, app.Problem
		out.Code = string(monitoring.Classify(app.Problem))
	default:
		out.State = "unknown"
	}
	return out
}

// Sections adds the status report row to the server section of full reports.
func (r reading) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	d := r.reporter.Delivery()
	row := status.Row{Label: "Status reports", Value: "Off", Mark: status.Off}
	if d.Enabled {
		row.Value, row.Mark = "Sending to "+r.reporter.Host()+" every "+strs.Rounded(d.Interval), status.Good
		switch {
		case !d.Sender:
			row.Value = "Standing by for " + r.reporter.Host()
		case d.Outcome != "":
			row.Rows = append(row.Rows, status.Row{Label: "Last report", Value: strs.Capital(d.Outcome) + ", " +
				strs.Rounded(time.Since(d.Last)) + " ago"})
			if d.Outcome != Stored {
				row.Mark = status.Warn
			}
		}
	} else if d.Malformed {
		row.Mark = status.Bad
	}
	if d.Note != "" {
		row.Notes = append(row.Notes, d.Note)
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
