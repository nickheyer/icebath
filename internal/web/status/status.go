package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	web *web.Web
}

func Register(host *status.Status, w *web.Web) {
	host.Register(report{web: w})
}

// The services that answer web searches and read pages: what answers now in the brief report, and each service with how it stands and
// its keys in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Web", Value: strs.Filled(r.web.InUse(cfg), "Nothing answers searches"), Mark: status.Good}
	if !r.web.Available(cfg) {
		row.Mark = status.Off
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
	}
	for _, backend := range r.web.Backends(cfg) {
		standing := r.web.Standing(cfg, backend)
		service := status.Row{Label: backend.Title, Value: standing.State, Mark: status.Off}
		if standing.Usable {
			service.Mark = status.Good
		}
		var does []string
		if standing.Searching {
			does = append(does, "answers searches")
		}
		if standing.Reading {
			does = append(does, "reads pages")
		}
		if standing.Rotating {
			does = append(does, "takes turns with the other free services")
		}
		if len(does) > 0 {
			service.Notes = append(service.Notes, strs.Full("It "+strs.And(does)))
		}
		for _, key := range backend.Settings {
			_, setting, ok := cfg.Setting(key)
			if !ok || !setting.Secret {
				continue
			}
			if value := cfg.GetString(key); value != "" {
				service.Rows = append(service.Rows, status.Row{Label: setting.Title, Secret: value})
			}
		}
		row.Rows = append(row.Rows, service)
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
