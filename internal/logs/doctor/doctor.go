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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The exits check reports the processes that ended without stopping within this span
const lately = 7 * 24 * time.Hour

// Free bytes under which the disk that holds the logs is about to fill
const nearlyFull = 8 << 20

type checks struct {
	logs *logs.Logs
}

// Register adds the logs checks to the doctor: whether the logs folders take writes and every log in them is the user's to write, whether
// icebath writes every log, and whether an icebath process ended without stopping lately
func Register(host *doctor.Doctor, lg *logs.Logs) {
	host.Register(checks{logs: lg})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "logs.files", Title: "Log files", Area: doctor.AreaStorage, Order: 40, Run: c.files},
		{Name: "logs.exits", Title: "Processes that ended", Area: doctor.AreaInstall, Order: 60, Run: c.exits},
	}
}

// files checks that the profile logs folder and the shared logs folder take writes and each file in them is the user's to write, that
// icebath writes every log, and that the disk with those folders has room
func (c checks) files(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	dirs := []string{c.logs.FolderOf(cfg.Profile())}
	if own := c.logs.Folder(); !slices.Contains(dirs, own) {
		dirs = append(dirs, own)
	}
	for _, dir := range dirs {
		out = append(out, folder(dir)...)
		if free, _, ok := fsx.Disk(existing(dir)); ok && free < nearlyFull {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The disk that holds the logs is about to fill",
				Detail: dir + ", " + strs.Size(float64(free)) + " free", Key: "room:" + dir,
				Fix: "Free some space on that disk. Once it is full nothing more is logged."})
		}
	}
	for at, failure := range c.logs.Failing() {
		finding := doctor.Finding{Status: doctor.Fail, Text: filepath.Base(at) + " can't be written",
			Detail: at + ": " + doctor.Said(failure.Err) + ", since " + failure.Since.Local().Format(time.DateTime), Key: "failing:" + at,
			Fix: "Make the file and its folder writable by the user icebath runs as. Its records are lost until then."}
		if full(failure.Err) {
			finding.Text = "The disk that holds " + filepath.Base(at) + " is full"
			finding.Fix = "Free some space on that disk. Nothing more is logged until there is room."
		}
		out = append(out, finding)
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "The logs folders take writes and every log in them is yours"}}, nil
	}
	return out, nil
}

// folder checks that the logs folder takes writes and that each file in it is the user's to write. A file or folder that another user
// owns gets a finding, with a repair while icebath runs as root
func folder(dir string) []doctor.Finding {
	var out []doctor.Finding
	if err := probe(existing(dir)); err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "The logs folder is not writable", Detail: dir + ": " + doctor.Said(err),
			Key: "folder:" + dir, Fix: "Make the folder writable by the user icebath runs as. Nothing is logged there until then."}
		if full(err) {
			finding.Text, finding.Fix = "The disk that holds the logs is full", "Free some space on that disk. Nothing is logged until there is room."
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
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: entry.Name() + " can't be written", Detail: at + ": " + doctor.Said(err),
					Key: "unwritable:" + at, Fix: "Make it writable by the user icebath runs as, or remove it so icebath makes it again."})
			} else {
				f.Close()
			}
		}
		return nil
	})
	return out
}

// owned returns the finding for a log file or a logs folder that another user owns, for example one made while icebath ran under sudo.
// While icebath runs as root, a repair gives it back to the parent folder's owner. Without root, the fix gives the command to run
func owned(at string, folder bool) doctor.Finding {
	what := "A log file"
	if folder {
		what = "A logs folder"
	}
	finding := doctor.Finding{Status: doctor.Fail, Text: what + " belongs to another user", Detail: at, Key: "owner:" + at,
		Fix: "Give it back to the user icebath runs as: sudo chown -R " + user() + " " + at + ". It was made while icebath ran as " +
			"another user, such as under sudo, and icebath can't write it now."}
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
			return "Gave " + at + " to the owner of the folder it is in.", nil
		}
	}
	return finding
}

// user returns the name of the user that runs this process, in the form chown takes
func user() string {
	for _, name := range []string{"USER", "USERNAME", "LOGNAME"} {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return "$USER"
}

// probe writes and removes a file in the folder and returns the failure that stopped it
func probe(dir string) error {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// existing returns the folder when it exists, otherwise the nearest folder above it that exists, because a log made in the folder makes
// every folder it needs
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

// full reports whether the failure comes from a full disk
func full(err error) bool {
	said := strings.ToLower(err.Error())
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(said, "no space left") || strings.Contains(said, "not enough space") ||
		strings.Contains(said, "disk is full")
}

// exits reports the icebath processes that ended without stopping in the last week. Crashes, startup watchdog exits, other exits that a
// process recorded with a reason, and the remaining ends each get a separate finding. A process that recorded its reason is never counted
// with the crashes or with the processes that were killed or lost power
func (c checks) exits(context.Context, *config.Config) ([]doctor.Finding, error) {
	var ended, crashed, stalled, stopped []string
	for _, exit := range c.logs.Exits() {
		if time.Since(exit.Found) > lately {
			continue
		}
		said := "icebath " + exit.Kind() + " " + exit.Version + " that started " + exit.Started.Local().Format(time.DateTime)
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
			Fix: "/logs crash shows what it said as it died. Share it with /debug when you ask for help."})
	}
	if len(stalled) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The startup watchdog ended a stalled server start " + times(len(stalled)) +
			" in the last week", Detail: strings.Join(stalled, "; "), Key: "stalled",
			Fix: "Each time, the server did not start serving within the startup timeout and showed no progress. startup-watchdog.log in the " +
				"logs folder has the goroutine stacks for each stalled start. For a server that starts slowly on purpose, raise Startup timeout " +
				"in /settings under Startup and exit."})
	}
	if len(stopped) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath ended itself " + times(len(stopped)) + " in the last week",
			Detail: strings.Join(stopped, "; "), Key: "stopped",
			Fix: "Each entry gives the reason that the process recorded before it ended. /logs shows what it did last before each time."})
	}
	if len(ended) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath ended without stopping " + times(len(ended)) + " in the last week",
			Detail: strings.Join(ended, "; "), Key: "ended",
			Fix: "It was killed, or the computer lost power or ran out of memory. /logs shows what it did last before each time."})
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "No icebath process crashed in the last week"}}, nil
	}
	return out, nil
}

// times writes a count of times in words
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return strs.Count(n, "time")
}
