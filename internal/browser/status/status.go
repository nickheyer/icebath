package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	browser *browser.Browser
}

func Register(host *status.Status, br *browser.Browser) {
	host.Register(report{browser: br})
}

// Where the agent's browser opens pages, in the full report: the cloud service with its keys, or the Chromium of this computer and where
// it is
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	row := status.Row{Label: "Browser", Mark: status.Good}
	cloud, err := r.browser.Cloud(cfg)
	switch {
	case err != nil:
		row.Value, row.Mark, row.Notes = "Can't be used", status.Bad, []string{strs.Full(err.Error())}
	case cloud != nil:
		row.Value = cloud.Title + ", in the cloud"
		for _, key := range cloud.Keys {
			item := status.Row{Label: key.Env, Value: "Not set", Mark: status.Bad}
			if value := cfg.Getenv(key.Env); value != "" {
				item = status.Row{Label: key.Env, Secret: value}
			}
			row.Rows = append(row.Rows, item)
		}
	default:
		row.Value = "Chromium of this computer"
		if exe := r.browser.Resolved(cfg); exe != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Program", Value: exe})
			if managed := r.browser.Managed(); managed != "" && managed == exe {
				row.Rows[len(row.Rows)-1].Value += ", installed by icebath"
			}
		} else {
			row.Value, row.Mark = "No Chromium on this computer", status.Warn
			row.Notes = []string{r.browser.MissingHint(cfg)}
		}
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
