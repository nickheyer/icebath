package browser

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct{}

func registerStatus(registry *status.Registry) {
	registry.Register(report{})
}

// Sections returns nil because browser status is reported by the browser host.
func (report) Sections(context.Context, status.Ask) []status.Section {
	return nil
}

// Logs returns process output log files captured by the browser tools.
func (report) Logs(cfg *config.Config) []status.Log {
	var out []status.Log
	for _, capture := range tools.Captures(cfg) {
		// Each is the output of a browser process that runs on.
		out = append(out, status.Log{Title: capture.Title, Path: capture.Path, Held: true})
	}
	return out
}
