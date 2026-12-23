package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lately limits unexpected exit reporting to the past week.
const lately = 7 * 24 * time.Hour

// nearlyFull is the free-space threshold below which a low-disk warning is reported.
const nearlyFull = 8 << 20

type checks struct {
	logs *logs.Logs
}

// Register registers log writability, disk space, and unexpected exit checks with doctor.
func Register(host *doctor.Doctor, lg *logs.Logs) {
	host.Register(checks{logs: lg})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "logs.files", Title: "Log files", Area: doctor.AreaStorage, Order: 40, Run: c.files},
		{Name: "logs.exits", Title: "Processes that ended", Area: doctor.AreaInstall, Order: 60, Run: c.exits},
	}
}

// files checks log directory writability, disk space, ownership, and active write failures.
func (c checks) files(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	dirs := []string{c.logs.FolderOf(cfg.Profile())}
	if own := c.logs.Folder(); !slices.Contains(dirs, own) {
		dirs = append(dirs, own)
	}
	for _, dir := range dirs {
		out = append(out, folder(dir)...)
		if free, _, ok := fsx.Disk(existing(dir)); ok && free < nearlyFull {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Log disk is nearly full",
				Detail: dir + ", " + strs.Size(float64(free)) + " free", Key: "room:" + dir,
				Fix: "Free space on that disk. Logging stops when the disk is full."})
		}
	}
	for at, failure := range c.logs.Failing() {
		finding := doctor.Finding{Status: doctor.Fail, Text: filepath.Base(at) + " is not writable",
			Detail: at + ": " + doctor.Said(failure.Err) + ", since " + failure.Since.Local().Format(time.DateTime), Key: "failing:" + at,
			Fix: "Make the file and folder writable by the icebath user. Records are lost until fixed."}
		if full(failure.Err) {
			finding.Text = "Disk holding " + filepath.Base(at) + " is full"
			finding.Fix = "Free space on that disk. Logging stops until space is available."
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "Logs folders are writable and owned by the current user"}}, nil
	}
	return out, nil
}

// folder checks directory writability, file ownership, and regular log writability, offering root auto-repair for ownership mismatches.
func folder(dir string) []doctor.Finding {
	var out []doctor.Finding
	if err := probe(existing(dir)); err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "Logs folder is not writable", Detail: dir + ": " + doctor.Said(err),
			Key: "folder:" + dir, Fix: "Make the folder writable by the icebath user. Logging there stops until fixed."}
		if full(err) {
			finding.Text, finding.Fix = "Log disk is full", "Free space on that disk. Logging stops until space is available."
		}
		out = append(out, finding)
	}
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if logx.Foreign(at) {
			out = append(out, owned(at, entry.IsDir()))
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if name := entry.Name(); entry.Type().IsRegular() && (strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".jsonl")) {
			if f, err := os.OpenFile(at, os.O_WRONLY|os.O_APPEND, 0); err != nil {
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: entry.Name() + " is not writable", Detail: at + ": " + doctor.Said(err),
					Key: "unwritable:" + at, Fix: "Make it writable by the icebath user, or remove it so icebath recreates it."})
			} else {
				f.Close()
			}
		}
		return nil
	})
	return out
}

// owned builds a finding for a log file or folder owned by another user, with an auto-repair when running as root.
func owned(at string, folder bool) doctor.Finding {
	what := "A log file"
	if folder {
		what = "A logs folder"
	}
	finding := doctor.Finding{Status: doctor.Fail, Text: what + " belongs to another user", Detail: at, Key: "owner:" + at,
		Fix: "Change ownership to the icebath user: sudo chown -R " + user() + " " + at + ". Created while running as another user (for " +
			"example under sudo)."}
	if os.Geteuid() == 0 {
		finding.Repair = func(context.Context) (string, error) {
			err := filepath.WalkDir(at, func(path string, _ fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				return logx.Adopt(path)
			})
			if err != nil {
				return "", err
			}
			return "Changed ownership of " + at + " to match its parent folder.", nil
		}
	}
	return finding
}

// user returns the current username for chown suggestions.
func user() string {
	for _, name := range []string{"USER", "USERNAME", "LOGNAME"} {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return "$USER"
}

// probe verifies write access in dir by creating and removing a temporary file.
func probe(dir string) error {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// existing returns dir or its nearest existing ancestor directory.
func existing(dir string) string {
	for !fsx.IsDir(dir) {
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return dir
}

// full reports whether err indicates an out-of-space condition.
func full(err error) bool {
	said := strings.ToLower(err.Error())
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(said, "no space left") || strings.Contains(said, "not enough space") ||
		strings.Contains(said, "disk is full")
}

// exits reports unexpected process exits from the past week, grouped by crashes, watchdog timeouts, recorded exits, and unrecorded kills.
func (c checks) exits(context.Context, *config.Config) ([]doctor.Finding, error) {
	var ended, crashed, stalled, stopped []string
	for _, exit := range c.logs.Exits() {
		if time.Since(exit.Found) > lately {
			continue
		}
		said := strs.Capital(exit.Kind()) + " " + exit.Version + " started " + exit.Started.Local().Format(time.DateTime)
		switch {
		case exit.Reason == launch.StartupStalled:
			stalled = append(stalled, said+". "+exit.Why())
		case exit.Reason != "":
			stopped = append(stopped, said+". "+exit.Why())
		case exit.Crashed:
			crashed = append(crashed, said)
		default:
			ended = append(ended, said)
		}
	}
	var out []doctor.Finding
	if len(crashed) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "icebath crashed " + times(len(crashed)) + " in the last week",
			Detail: strings.Join(crashed, "; "), Key: "crashed",
			Fix: "Run /logs crash to view crash output. Share it with /debug when requesting help."})
	}
	if len(stalled) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn,
			Text:   "Startup watchdog ended a stalled server start " + times(len(stalled)) + " in the last week",
			Detail: strings.Join(stalled, "; "), Key: "stalled",
			Fix: "The server did not begin serving within the startup timeout and showed no progress. Check startup-watchdog.log in the " +
				"logs folder for goroutine stacks, or raise the timeout with /settings " + launchconfig.StartupTimeout + "."})
	}
	if len(stopped) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath exited with a recorded reason " + times(len(stopped)) +
			" in the last week", Detail: strings.Join(stopped, "; "), Key: "stopped",
			Fix: "Each entry shows the exit reason. Check /logs for prior activity."})
	}
	if len(ended) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath exited unexpectedly " + times(len(ended)) + " in the last week",
			Detail: strings.Join(ended, "; "), Key: "ended",
			Fix: "The process was killed, lost power, or ran out of memory. Check /logs for prior activity."})
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "No icebath process crashed in the last week"}}, nil
	}
	return out, nil
}

// times formats a small count as a frequency adverb ("once", "twice", or "N times").
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return strs.Count(n, "time")
}
