package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
		{Name: "diagnostics.stop", Title: "Service stop timeout", Area: doctor.AreaSystem, Order: 55, Run: c.stop},
		{Name: "diagnostics.profile", Title: "CPU profile", Area: doctor.AreaSystem, Order: 56, Run: c.profile},
	}
}

// profile reports where the continuous CPU profile from settings records, and offers to keep only the file name of a setting that names
// a file outside the logs folder, which the profile writer moves into the profiles folder.
func (c checks) profile(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	path, moved := c.diagnostics.ProfilePath()
	switch {
	case path == "":
		return nil, nil
	case !moved:
		return []doctor.Finding{{Status: doctor.Good, Text: "CPU profile records while icebath runs", Detail: path}}, nil
	}
	name := filepath.Base(path)
	finding := doctor.Finding{Status: doctor.Warn, Text: "The CPU profile setting names a file outside the logs folder", Detail: path,
		Key: "outside"}
	_, setting, _ := cfg.Setting(diagnosticsconfig.CPUProfile)
	switch source, variable := cfg.Source(setting); source {
	case config.FromEnvironment:
		finding.Fix = "Set " + variable + " to a file name such as " + name + ", which is kept in the profiles folder under logs."
	case config.FromManaged:
		finding.Fix = "Ask your administrator to set CPU profile to a file name such as " + name + "."
	default:
		finding.Fix = "Set /settings " + diagnosticsconfig.CPUProfile + " to a file name such as " + name + ", which is kept in the " +
			"profiles folder under logs, or let /doctor fix change it."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(diagnosticsconfig.CPUProfile, name); err != nil {
				return "", err
			}
			return "Set CPU profile to " + name + ". It applies at the next start.", nil
		}
	}
	return []doctor.Finding{finding}, nil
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
			Fix: "Turn on /settings " + diagnosticsconfig.Watch + " so icebath exits cleanly with a dump instead of being killed when " +
				"memory runs out.",
			Repair: c.watch(cfg)})
	} else if levels.Set && levels.Last > levels.Budget {
		// Check whether Cache limit pushes the final threshold past the live-heap budget.
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Cache limit is too high for the memory limit", Key: "level",
			Detail: strs.Size(float64(levels.High)) + " set, " + strs.Size(float64(levels.Budget)) + " limit",
			Fix: "Lower /settings " + diagnosticsconfig.MemoryHigh + ", or clear it to use 70% of the memory limit, so icebath exits " +
				"cleanly before running out of memory.",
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
			Fix: "Point /settings " + diagnosticsconfig.DumpFolder + " to a folder, or move the existing file."}}, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return []doctor.Finding{{Status: doctor.Warn, Text: "Memory dump folder is unreadable", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Make the folder readable by the icebath user, or change /settings " + diagnosticsconfig.DumpFolder +
				"."}}, nil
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

// stop warns when systemd's stop timeout for this unit is shorter than the time a shutdown may take before the watchdog ends it.
func (c checks) stop(context.Context, *config.Config) ([]doctor.Finding, error) {
	a, ok := c.diagnostics.Alignment()
	if !ok {
		return nil, nil
	}
	detail := a.Unit + ": " + strs.Rounded(a.Timeout) + " set, " + strs.Rounded(a.Needed) + " needed"
	if !a.Short {
		return []doctor.Finding{{Status: doctor.Good, Text: "The systemd stop timeout covers shutdown", Detail: detail}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The systemd stop timeout is shorter than shutdown", Detail: detail, Key: "short",
		Fix: "Set TimeoutStopSec in " + a.Unit + " to at least " + strs.Rounded(a.Needed) + ", or lower /settings " +
			diagnosticsconfig.ShutdownGrace + ", so systemd does not kill icebath before it finishes stopping."}}, nil
}
