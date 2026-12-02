package status

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	debug *debug.Debug
}

func Register(host *status.Status, dg *debug.Debug) {
	host.Register(report{debug: dg})
}

// The debug reports shared and kept online, in the full report: how many, each with its address and when it is deleted, and the paste
// services a report goes to in their order
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	links := r.debug.Pending()
	shared := status.Row{Label: "Shared debug reports", Value: "None kept online", Mark: status.Off}
	if len(links) > 0 {
		shared = status.Row{Label: "Shared debug reports", Value: strs.Count(len(links), "paste") + " kept online", Mark: status.Warn,
			Notes: []string{"Anyone with their links can read them until they are deleted. /debug delete deletes one sooner."}}
		for _, link := range links {
			shared.Rows = append(shared.Rows, status.Row{Label: link.Title, Value: link.Address + ", deleted at " +
				link.Until.Local().Format(time.DateTime)})
		}
	}
	services := status.Row{Label: "Paste services"}
	for _, service := range r.debug.Ordered() {
		services.Rows = append(services.Rows, status.Row{Label: service.Title, Value: service.Site, Notes: []string{r.debug.Fate(service)}})
	}
	return []status.Section{{Name: status.Logs, Rows: []status.Row{shared, services}}}
}
