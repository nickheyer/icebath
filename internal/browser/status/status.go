package status

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	browser *browser.Browser
}

func Register(host *status.Status, br *browser.Browser) status.Registrant {
	told := report{browser: br}
	host.Register(told)
	return told
}

// Sections returns status details for the configured cloud provider or local Chromium binary.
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
		row.Value = cloud.Title + " (cloud)"
		for _, key := range cloud.Keys {
			item := status.Row{Label: key.Env, Mark: status.Bad}
			if value := cfg.Getenv(key.Env); value != "" {
				item = status.Row{Label: key.Env, Secret: value}
			}
			row.Rows = append(row.Rows, item)
		}
	default:
		row.Value = "Local Chromium"
		if exe := r.browser.Resolved(cfg); exe != "" {
			row.Rows = append(row.Rows, status.Row{Label: "Program", Value: exe})
			if managed := r.browser.Managed(); managed != "" && managed == exe {
				row.Rows[len(row.Rows)-1].Value += " (managed by icebath)"
			}
		} else {
			row.Value, row.Mark = "No Chromium found on this computer", status.Warn
			row.Notes = []string{r.browser.MissingHint(cfg)}
		}
	}
	return []status.Section{{Name: status.Tools, Rows: []status.Row{row}}}
}
