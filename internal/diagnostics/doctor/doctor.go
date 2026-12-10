package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// recent is the lookback window for reporting a prior out-of-memory shutdown.
const recent = 7 * 24 * time.Hour

type checks struct {
	diagnostics *diagnostics.Diagnostics
}

// Register adds diagnostics memory and dump checks to host.
func Register(host *doctor.Doctor, di *diagnostics.Diagnostics) {
	host.Register(checks{diagnostics: di})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "diagnostics.memory", Title: "Memory use", Area: doctor.AreaSystem, Order: 50, Run: c.memory},
		{Name: "diagnostics.dumps", Title: "Memory dumps", Area: doctor.AreaStorage, Order: 90, Run: c.dumps},
	}
}

// memory reports high heap usage, misconfigured Cache limit or monitor settings, and recent OOM-prevention shutdowns.
func (c checks) memory(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	levels, heap := c.diagnostics.Levels(), c.diagnostics.Heap()
	var findings []doctor.Finding
	detail := strs.Size(float64(heap)) + " of " + strs.Size(float64(levels.Budget))
	switch {
	case heap >= levels.High:
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Memory use exceeds " + levels.Reached(),
			Detail: detail, Key: "high", Fix: "Close sessions you no longer need, or restart icebath. /heapdump writes a memory dump " +
				"that you can share for support."})
	case heap >= levels.Warn:
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Memory use is high", Detail: detail, Key: "large"})
	default:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Memory use is well within the limit",
			Detail: detail})
	}
	if !cfg.GetBool(diagnosticsconfig.Watch) {
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Memory monitor is off", Key: "watch",
			Fix:    "Enable Memory monitor in /settings so icebath exits cleanly with a dump instead of being killed when memory runs out.",
			Repair: c.watch(cfg)})
	} else if levels.Set && levels.Last > levels.Budget {
		// Check whether Cache limit pushes the final threshold past the live-heap budget.
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Cache limit is too high for the memory limit", Key: "level",
			Detail: strs.Size(float64(levels.High)) + " set, " + strs.Size(float64(levels.Budget)) + " limit",
			Fix: "Lower Cache limit in /settings, or clear it to use 70% of the memory limit, so icebath exits cleanly before running out " +
				"of memory.",
			Repair: c.level(cfg)})
	}
	for _, dump := range c.diagnostics.Dumps() {
		if dump.Trigger == diagnostics.Last && time.Since(dump.At) < recent {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "icebath exited due to low memory within the past week",
				Detail: strs.Rounded(time.Since(dump.At)) + " ago, " + filepath.Clean(dump.Main()), Key: "ended",
				Fix: "Share the dump for support, like /debug shares logs. It contains only symbol names and memory statistics."})
			break
		}
	}
	return findings, nil
}

// watch returns a repair that enables Memory monitor.
func (c checks) watch(cfg *config.Config) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Change(diagnosticsconfig.Watch, true); err != nil {
			return "", err
		}
		return "Enabled Memory monitor.", nil
	}
}

// level returns a repair that clears Cache limit so the monitor uses its default threshold.
func (c checks) level(cfg *config.Config) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Change(diagnosticsconfig.MemoryHigh, nil); err != nil {
			return "", err
		}
		return "Cleared Cache limit. Memory monitor now triggers at " + c.diagnostics.Levels().Reached() + ".", nil
	}
}

// dumps checks dump folder accessibility and reports storage usage. Repair deletes all saved dumps.
func (c checks) dumps(context.Context, *config.Config) ([]doctor.Finding, error) {
	folder := c.diagnostics.Folder()
	if info, err := os.Stat(folder); err == nil && !info.IsDir() {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Memory dump folder is a file", Detail: filepath.Clean(folder), Key: "file",
			Fix: "Point Dump folder in /settings to a folder, or move the existing file."}}, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Memory dump folder is unreadable", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Make the folder readable by the icebath user, or change Dump folder in /settings."}}, nil
	}
	dumps := c.diagnostics.Dumps()
	if len(dumps) == 0 {
		return nil, nil
	}
	var total int64
	for _, dump := range dumps {
		total += dump.Size
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Saved memory dumps on disk", Key: "kept",
		Detail: strs.Count(len(dumps), "dump") + ", " + strs.Size(float64(total)) + ", in " + filepath.Clean(folder),
		Fix:    "Delete old dumps when no longer needed. Dumps beyond Storage limit are pruned automatically.",
		Repair: func(context.Context) (string, error) {
			var errs []error
			for _, dump := range dumps {
				for _, path := range []string{dump.Profile, dump.Facts} {
					if path != "" {
						if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
							errs = append(errs, err)
						}
					}
				}
			}
			if err := errors.Join(errs...); err != nil {
				return "", err
			}
			return "Deleted " + strs.Count(len(dumps), "memory dump") + ".", nil
		}}}, nil
}
