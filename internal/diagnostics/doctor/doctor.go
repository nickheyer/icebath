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

// How recent a dump of the last level is for the end it tells of to be worth a word
const recent = 7 * 24 * time.Hour

type checks struct {
	diagnostics *diagnostics.Diagnostics
}

// Whether the memory of icebath nears what it may use or ended it of late, and what the memory dumps it keeps take
func Register(host *doctor.Doctor, di *diagnostics.Diagnostics) {
	host.Register(checks{diagnostics: di})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "diagnostics.memory", Title: "Memory use", Area: doctor.AreaSystem, Order: 50, Run: c.memory},
		{Name: "diagnostics.dumps", Title: "Memory dumps", Area: doctor.AreaStorage, Order: 90, Run: c.dumps},
	}
}

// memory reports whether this process's live heap is near its limit, whether a Cache limit set too high puts the clean ending past the
// memory limit, and whether icebath stopped itself for lack of memory in the last week.
func (c checks) memory(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	levels, heap := c.diagnostics.Levels(), c.diagnostics.Heap()
	var findings []doctor.Finding
	detail := strs.Size(float64(heap)) + " of " + strs.Size(float64(levels.Budget))
	switch {
	case heap >= levels.High:
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Memory use is above " + levels.Reached(),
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
			Fix:    "Turn Memory monitor on in /settings so icebath ends cleanly with a dump rather than be killed when its memory runs out.",
			Repair: c.watch(cfg)})
	} else if levels.Set && levels.Last > levels.Budget {
		// The last level follows a Cache limit set high, so the clean ending lies past what the live heap may come to
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Cache limit is too high for the memory limit", Key: "level",
			Detail: strs.Size(float64(levels.High)) + " set, " + strs.Size(float64(levels.Budget)) + " limit",
			Fix: "Lower Cache limit in /settings, or leave it empty to use 70% of the memory limit, so icebath ends cleanly with a dump " +
				"before its memory runs out.",
			Repair: c.level(cfg)})
	}
	for _, dump := range c.diagnostics.Dumps() {
		if dump.Trigger == diagnostics.Last && time.Since(dump.At) < recent {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "icebath ended itself for lack of memory in the last week",
				Detail: strs.Rounded(time.Since(dump.At)) + " ago, " + filepath.Clean(dump.Main()), Key: "ended",
				Fix: "Share the dump for support, the same way /debug shares logs. It contains only code names and " +
					"numbers."})
			break
		}
	}
	return findings, nil
}

// Turns Memory monitor on, as the repair of the finding that it is off
func (c checks) watch(cfg *config.Config) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Change(diagnosticsconfig.Watch, true); err != nil {
			return "", err
		}
		return "Memory monitor is on.", nil
	}
}

// Removes Cache limit, as the repair of the finding that it is too high, so the memory watch acts at its share of the limit again
func (c checks) level(cfg *config.Config) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Change(diagnosticsconfig.MemoryHigh, nil); err != nil {
			return "", err
		}
		return "Cache limit is removed, so the memory watch acts at " + c.diagnostics.Levels().Reached() + " again.", nil
	}
}

// dumps reports the memory dumps' disk use and whether their folder is writable. Repairing deletes every dump.
func (c checks) dumps(context.Context, *config.Config) ([]doctor.Finding, error) {
	folder := c.diagnostics.Folder()
	if info, err := os.Stat(folder); err == nil && !info.IsDir() {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The memory dump folder is a file", Detail: filepath.Clean(folder), Key: "file",
			Fix: "Point Dump folder in /settings at a folder, or move the file away."}}, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The memory dump folder can't be read", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Make the folder readable by the user icebath runs as, or point Dump folder in /settings elsewhere."}}, nil
	}
	dumps := c.diagnostics.Dumps()
	if len(dumps) == 0 {
		return nil, nil
	}
	var total int64
	for _, dump := range dumps {
		total += dump.Size
	}
	return []doctor.Finding{{Status: doctor.Note, Text: "Memory dumps are kept", Key: "kept",
		Detail: strs.Count(len(dumps), "dump") + ", " + strs.Size(float64(total)) + ", in " + filepath.Clean(folder),
		Fix:    "Delete them when they are no longer needed. The oldest are deleted automatically past Storage limit.",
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
