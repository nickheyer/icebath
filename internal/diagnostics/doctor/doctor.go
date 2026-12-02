package doctor

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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
		{Name: "diagnostics.memory", Title: "Memory of icebath", Area: doctor.AreaSystem, Order: 50, Run: c.memory},
		{Name: "diagnostics.dumps", Title: "Memory dumps", Area: doctor.AreaStorage, Order: 90, Run: c.dumps},
	}
}

// Whether the live heap of this process nears what it may use, and whether icebath ended itself for lack of memory in the last week
func (c checks) memory(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	levels, heap := c.diagnostics.Levels(), c.diagnostics.Heap()
	var findings []doctor.Finding
	detail := strs.Size(float64(heap)) + " of " + strs.Size(float64(levels.Budget))
	switch {
	case heap >= levels.High:
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The memory of icebath is above 70% of what it may use",
			Detail: detail, Key: "high", Fix: "Close the sessions you no longer need, or start icebath again. /heapdump writes a dump of what " +
				"holds the memory, to share with the person who helps you."})
	case heap >= levels.Warn:
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "The memory of icebath is large", Detail: detail, Key: "large"})
	default:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "The memory of icebath is well within what it may use",
			Detail: detail})
	}
	if !cfg.GetBool(diagnosticsconfig.Watch) {
		findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Memory watch is off", Key: "watch",
			Fix:    "Turn Memory watch on in /settings so icebath ends cleanly with a dump rather than be killed when its memory runs out.",
			Repair: c.watch(cfg)})
	}
	for _, dump := range c.diagnostics.Dumps() {
		if dump.Trigger == diagnostics.Last && time.Since(dump.At) < recent {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "icebath ended itself for lack of memory in the last week",
				Detail: strs.Rounded(time.Since(dump.At)) + " ago, " + fsx.Tilde(dump.Main()), Key: "ended",
				Fix: "Share the dump with the person who helps you, as /debug shares the logs; it holds the names of the code and its " +
					"numbers alone."})
			break
		}
	}
	return findings, nil
}

// Turns Memory watch on, as the repair of the finding that it is off
func (c checks) watch(cfg *config.Config) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		if err := cfg.Change(diagnosticsconfig.Watch, true); err != nil {
			return "", err
		}
		return "Memory watch is on.", nil
	}
}

// What the memory dumps take and whether their folder takes writes; repairing deletes every dump
func (c checks) dumps(context.Context, *config.Config) ([]doctor.Finding, error) {
	folder := c.diagnostics.Folder()
	if info, err := os.Stat(folder); err == nil && !info.IsDir() {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The folder of the memory dumps is a file", Detail: fsx.Tilde(folder), Key: "file",
			Fix: "Point Dump folder in /settings at a folder, or move the file away."}}, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return []doctor.Finding{{Status: doctor.Warn, Text: "The folder of the memory dumps can't be read", Detail: doctor.Said(err),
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
		Detail: strs.Count(len(dumps), "dump") + ", " + strs.Size(float64(total)) + ", in " + fsx.Tilde(folder),
		Fix:    "Delete them once nobody needs them. The oldest go by themselves past Dump space.",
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
