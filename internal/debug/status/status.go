package status

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	debug *debug.Debug
}

func Register(host *status.Status, dg *debug.Debug) {
	host.Register(report{debug: dg})
}

// Sections reports pending shared debug pastes and configured paste services in full status reports.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	now := time.Now()
	links := r.debug.Pending()
	shared := status.Row{Label: "Shared debug reports", Value: "None online", Mark: status.Off}
	if len(links) > 0 {
		shared = status.Row{Label: "Shared debug reports", Value: strs.Count(len(links), "paste") + " online", Mark: status.Warn,
			Notes: []string{"Anyone with these links can read them until deleted. Run /debug delete to delete one early."}}
		for _, link := range links {
			when := "deleted at " + link.Until.Local().Format(time.DateTime)
			if !link.Until.After(now) {
				when = "deleting on the next sweep"
			}
			shared.Rows = append(shared.Rows, status.Row{Label: link.Title, Value: link.Address + ", " + when})
		}
	}
	services := status.Row{Label: "Paste services"}
	for _, service := range r.debug.Ordered() {
		services.Rows = append(services.Rows, status.Row{Label: service.Title, Value: service.Site, Notes: []string{r.debug.Fate(service)}})
	}
	return []status.Section{{Name: status.Logs, Rows: []status.Row{shared, services}}}
}
