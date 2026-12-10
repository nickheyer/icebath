package status

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	diagnostics *diagnostics.Diagnostics
}

// Register adds the diagnostics section to host.
func Register(host *status.Status, di *diagnostics.Diagnostics) {
	host.Register(report{diagnostics: di})
}

// Sections reports live heap usage against thresholds, saved memory dumps, and active CPU profiling.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg, levels, heap := ask.Config, r.diagnostics.Levels(), r.diagnostics.Heap()
	memory := status.Row{Label: "Memory usage", Value: strs.Size(float64(heap)) + " live heap / " + strs.Size(float64(levels.Budget)) +
		" budget", Notes: []string{"Budget source: " + levels.From + "."}}
	switch {
	case !cfg.GetBool(diagnosticsconfig.Watch):
		memory.Mark = status.Off
		memory.Notes = append(memory.Notes, "Memory monitor is off, so caches will not be cleared automatically under memory pressure.")
	case heap >= levels.High:
		memory.Mark = status.Warn
		memory.Notes = append(memory.Notes, "Above "+levels.Reached()+", the memory monitor clears caches and writes a dump.")
	default:
		memory.Mark = status.Good
		if levels.Set {
			memory.Notes = append(memory.Notes, "At "+levels.Reached()+", the memory monitor clears caches and writes a dump.")
		}
	}
	rows := []status.Row{memory}
	dumps := r.diagnostics.Dumps()
	kept := status.Row{Label: "Memory dumps", Value: "None, in " + filepath.Clean(r.diagnostics.Folder()), Mark: status.Off}
	if len(dumps) > 0 {
		var total int64
		for _, dump := range dumps {
			total += dump.Size
		}
		kept = status.Row{Label: "Memory dumps", Value: strs.Count(len(dumps), "dump") + ", " + strs.Size(float64(total)) + ", in " +
			filepath.Clean(r.diagnostics.Folder()), Notes: []string{"Latest: " + strs.Rounded(time.Since(dumps[0].At)) + " ago. Use /heapdump list to view all dumps."}}
	}
	rows = append(rows, kept)
	if path := strings.TrimSpace(cfg.GetString(diagnosticsconfig.CPUProfile)); path != "" {
		rows = append(rows, status.Row{Label: "CPU profile", Value: "Written to " + path, Mark: status.Good,
			Notes: []string{"While CPU profiling is enabled, each icebath process writes a separate profile file."}})
	}
	return []status.Section{{Name: status.Computer, Rows: rows}}
}
