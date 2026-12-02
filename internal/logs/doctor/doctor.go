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
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How far back a process that ended without stopping is told of
const lately = 7 * 24 * time.Hour

// Free bytes under which the disk that holds the logs is about to fill
const nearlyFull = 8 << 20

type checks struct {
	logs *logs.Logs
}

// Whether the logs folders take writes and every log in them is the user's to write, whether every log of icebath is written, and whether
// a process of icebath ended without stopping lately
func Register(host *doctor.Doctor, lg *logs.Logs) {
	host.Register(checks{logs: lg})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "logs.files", Title: "Log files", Area: doctor.AreaStorage, Order: 40, Run: c.files},
		{Name: "logs.exits", Title: "Processes that ended", Area: doctor.AreaInstall, Order: 60, Run: c.exits},
	}
}

// The logs folders of the profile and of no profile take writes and each file in them is the user's to write, no log of icebath fails to
// be written, and the disk that holds them has room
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

// Whether the logs folder takes writes and each file in it is the user's to write, a file of another user given back when icebath runs as
// root
func folder(dir string) []doctor.Finding {
	var out []doctor.Finding
	if err := probe(existing(dir)); err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "The logs folder takes no writes", Detail: dir + ": " + doctor.Said(err),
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

// Finding of a log or a folder of logs another user owns, as one made while icebath ran under sudo: given back to the owner of the folder
// above it by a repair while icebath runs as root, else by the command the person runs
func owned(at string, folder bool) doctor.Finding {
	what := "A log file"
	if folder {
		what = "A folder of logs"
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

// Name of the user this process runs as, as chown takes it
func user() string {
	for _, name := range []string{"USER", "USERNAME", "LOGNAME"} {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return "$USER"
}

// Writes and removes a file in the folder, the failure that stopped it
func probe(dir string) error {
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	f.Close()
	return os.Remove(name)
}

// The folder itself, or the nearest folder above it that is there, as a log made in it would make the folders it needs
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

// Whether the failure is of a disk that is full
func full(err error) bool {
	said := strings.ToLower(err.Error())
	return errors.Is(err, syscall.ENOSPC) || strings.Contains(said, "no space left") || strings.Contains(said, "not enough space") ||
		strings.Contains(said, "disk is full")
}

// Processes of icebath that ended without stopping in the last week, those that crashed apart
func (c checks) exits(context.Context, *config.Config) ([]doctor.Finding, error) {
	var ended, crashed []string
	for _, exit := range c.logs.Exits() {
		if time.Since(exit.Found) > lately {
			continue
		}
		said := "icebath " + exit.Purpose + " " + exit.Version + " that started " + exit.Started.Local().Format(time.DateTime)
		if exit.Crashed {
			crashed = append(crashed, said)
		} else {
			ended = append(ended, said)
		}
	}
	var out []doctor.Finding
	if len(crashed) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "icebath crashed " + times(len(crashed)) + " in the last week",
			Detail: strings.Join(crashed, "; "), Key: "crashed",
			Fix: "/logs crash shows what it said as it died. Share it with /debug when you ask for help."})
	}
	if len(ended) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: "icebath ended without stopping " + times(len(ended)) + " in the last week",
			Detail: strings.Join(ended, "; "), Key: "ended",
			Fix: "It was killed, or the computer lost power or ran out of memory. /logs shows what it did last before each time."})
	}
	if len(out) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "No process of icebath ended without stopping in the last week"}}, nil
	}
	return out, nil
}

// A count of times in words
func times(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	}
	return strs.Count(n, "time")
}
