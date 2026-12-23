package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/api"
	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	api *api.API
}

func Register(host *status.Status, ah *api.API) {
	host.Register(report{api: ah})
}

// Sections reports HTTP API status, model name, concurrency limit, CORS origins, route count, and today's traffic.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "HTTP API", Value: "Disabled", Mark: status.Off}
	if cfg.GetBool(apiconfig.Enabled) {
		row = status.Row{Label: "HTTP API", Value: "Available while the server runs, using model name " + strs.Filled(cfg.GetString(apiconfig.ModelName),
			cfg.Profile()), Mark: status.Good}
		runs := status.Row{Label: "Concurrent requests", Value: "Unlimited"}
		if most := cfg.GetInt(apiconfig.MaxRuns); most > 0 {
			runs.Value = "Up to " + strs.Count(most, "request")
		}
		row.Rows = append(row.Rows, runs)
		if origins := cfg.GetStringSlice(apiconfig.CORSOrigins); len(origins) > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Allowed origins", Value: strs.And(origins)})
		}
		if cfg.GetBool(apiconfig.DirectModels) {
			row.Rows = append(row.Rows, status.Row{Label: "Models", Value: "Clients can request any provider model"})
		}
		row.Rows = append(row.Rows, status.Row{Label: "Routes", Value: strs.Count(len(r.api.Routes()), "route")})
		today := r.api.Metrics(cfg.Profile())
		if today.Requests > 0 {
			row.Rows = append(row.Rows, status.Row{Label: "Today", Value: strs.Count(int(today.Requests), "request") + ", " +
				strs.Count(int(today.Tokens), "token") + ", 95% answered within " + today.P95.Round(time.Millisecond).String()})
		}
		if !today.Last.IsZero() {
			row.Rows = append(row.Rows, status.Row{Label: "Last request", Value: today.Last.Local().Format(time.DateTime)})
		}
	}
	return []status.Section{{Name: status.Server, Rows: []status.Row{row}}}
}
