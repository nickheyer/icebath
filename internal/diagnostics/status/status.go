package status

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	diagnostics *diagnostics.Diagnostics
}

// What the memory of this process comes to, what the memory watch acts at, the dumps kept and the profile written
func Register(host *status.Status, di *diagnostics.Diagnostics) {
	host.Register(report{diagnostics: di})
}

// Among the rows of this computer, in the full report: the live heap of this process against the levels of the memory watch, the memory
// dumps in their folder and the CPU profile being written
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg, levels, heap := ask.Config, r.diagnostics.Levels(), r.diagnostics.Heap()
	memory := status.Row{Label: "Memory of icebath", Value: strs.Size(float64(heap)) + " of live heap, of " + strs.Size(float64(levels.Budget)) +
		" it may use", Notes: []string{"What it may use comes from " + levels.From + "."}}
	switch {
	case !cfg.GetBool(diagnosticsconfig.Watch):
		memory.Mark = status.Off
		memory.Notes = append(memory.Notes, "Memory watch is off, so nothing acts as the memory nears what icebath may use.")
	case heap >= levels.High:
		memory.Mark = status.Warn
		memory.Notes = append(memory.Notes, "Above 70% of it, where the memory watch lets caches go and writes a dump.")
	default:
		memory.Mark = status.Good
	}
	rows := []status.Row{memory}
	dumps := r.diagnostics.Dumps()
	kept := status.Row{Label: "Memory dumps", Value: "None, in " + fsx.Tilde(r.diagnostics.Folder()), Mark: status.Off}
	if len(dumps) > 0 {
		var total int64
		for _, dump := range dumps {
			total += dump.Size
		}
		kept = status.Row{Label: "Memory dumps", Value: strs.Count(len(dumps), "dump") + ", " + strs.Size(float64(total)) + ", in " +
			fsx.Tilde(r.diagnostics.Folder()), Notes: []string{"The newest from " + strs.Rounded(time.Since(dumps[0].At)) + " ago. /heapdump " +
			"list lists them."}}
	}
	rows = append(rows, kept)
	if path := strings.TrimSpace(cfg.GetString(diagnosticsconfig.CPUProfile)); path != "" {
		rows = append(rows, status.Row{Label: "CPU profile", Value: "Written to " + path, Mark: status.Good,
			Notes: []string{"Every icebath process profiles its processor time while CPU profile names a file, a second one beside it."}})
	}
	return []status.Section{{Name: status.Computer, Rows: rows}}
}
