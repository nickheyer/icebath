package status

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	if path, _ := r.diagnostics.ProfilePath(); path != "" {
		rows = append(rows, status.Row{Label: "CPU profile", Value: "Written to " + path, Mark: status.Good,
			Notes: []string{"While CPU profiling is enabled, each icebath process writes a separate profile file."}})
	}
	rows = append(rows, r.host()...)
	return []status.Section{{Name: status.Computer, Rows: rows}}
}

// host builds rows for host memory pressure, swap, pressure stalls, and how the previous server life ended.
func (r report) host() []status.Row {
	m := r.diagnostics.Memory()
	row := status.Row{Label: "Memory pressure", Value: strs.Capital(m.Pressure), Mark: marks()[m.Pressure]}
	if m.Swap > 0 {
		row.Notes = append(row.Notes, strs.Size(float64(m.Swap))+" of swap in use.")
	}
	if s := m.MemoryStall; s != nil && s.FullAvg10 > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("Programs fully stalled waiting for memory %.1f%% of the last 10 seconds.", s.FullAvg10))
	}
	rows := []status.Row{row}
	prior := m.Prior
	var said string
	switch {
	case prior.OOMKill != "":
		said = "The previous server ended without shutting down, and the kernel killed a process for memory (" + prior.OOMKill + " scope)."
	case prior.Starved:
		said = "A watchdog ended the previous server while the computer was critically short of memory."
	case prior.Watchdog:
		said = "A watchdog ended the previous server."
	case prior.SuspectedOOM:
		said = "The previous server ended without shutting down while memory was critically low, likely killed for memory."
	case prior.Unclean:
		said = "The previous server ended without shutting down (killed, crashed, or the computer lost power)."
	}
	if said != "" {
		rows = append(rows, status.Row{Label: "Previous server", Value: prior.Reason, Mark: status.Warn, Notes: []string{said}})
	}
	if d := r.diagnostics.Disk(); d.Pressure != monitoring.PressureOK {
		rows = append(rows, status.Row{Label: "Disk pressure", Value: strs.Capital(d.Pressure), Mark: marks()[d.Pressure],
			Notes: []string{"Free space on the volume holding the settings folder is low. Free up space so sessions and logs can be saved."}})
	}
	return rows
}

// marks maps pressure levels to row marks.
var marks = sync.OnceValue(func() map[string]status.Mark {
	return map[string]status.Mark{monitoring.PressureOK: status.Good, monitoring.PressureElevated: status.Warn,
		monitoring.PressureCritical: status.Bad, monitoring.PressureUnknown: status.Off}
})

// Health fills the memory and disk readouts and why the previous server life ended.
func (r report) Health(_ context.Context, health *status.Health) {
	m := r.diagnostics.Memory()
	health.Memory = &status.Memory{Pressure: m.Pressure, Resident: m.Resident, Total: m.Total, Available: m.Available, Swap: m.Swap,
		Sampled: m.Sampled, Unclean: m.Prior.Unclean, SuspectedOOM: m.Prior.SuspectedOOM, Watchdog: m.Prior.Watchdog,
		Starved: m.Prior.Starved, OOMKill: m.Prior.OOMKill, Boot: m.Boot, MemoryStall: stall(m.MemoryStall), IOStall: stall(m.IOStall)}
	d := r.diagnostics.Disk()
	health.Disk = &status.Disk{Pressure: d.Pressure, Total: d.Total, Free: d.Free}
	if health.ExitReason == "" {
		health.ExitReason = m.Prior.Reason
	}
}

// stall converts a pressure stall readout, or nil when unread.
func stall(s *diagnostics.Stall) *status.Stall {
	if s == nil {
		return nil
	}
	return &status.Stall{SomeAvg10: s.SomeAvg10, SomeAvg60: s.SomeAvg60, FullAvg10: s.FullAvg10, FullAvg60: s.FullAvg60}
}
