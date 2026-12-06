package browser

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/nickheyer/icebath/v2/internal/status"
)

type report struct{}

func registerStatus(registry *status.Registry) {
	registry.Register(report{})
}

// Nothing: the browsers of a profile are in the report of the browser host
func (report) Sections(context.Context, status.Ask) []status.Section {
	return nil
}

// What the programs the browser tools started for the profile wrote, which the debug report carries the end of and the logs keep within
// their size as they grow
func (report) Logs(cfg *config.Config) []status.Log {
	var out []status.Log
	for _, capture := range tools.Captures(cfg) {
		out = append(out, status.Log{Title: capture.Title, Path: capture.Path})
	}
	return out
}
