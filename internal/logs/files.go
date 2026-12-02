package logs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// A log a person picks to read: one of icebath itself, read from the files of the profile and of the icebath folder as one, or one a feature
// keeps
type Log struct {
	// What a read picks it by, unique among the logs of a profile, such as icebath, errors or tool_calls
	Name  string
	Title string
	// Files it is read from as one
	Paths []string
	// A log of icebath itself, whose lines are records
	Own bool
	// Bytes it holds now, when it was last written, zero for never, and the files it turned over to that are kept
	Size    int64
	Written time.Time
	Older   int
}

// Files of a log a turned over file of it is named after: its name and the count of turns
var turned = regexp.MustCompile(`\.log\.\d+$`)

// The logs of the profile of the settings: those of icebath first, the warnings and errors and the parts kept apart after the one of every
// record, then the crash reports, then every log a feature keeps and every other log of the logs folders of the profile and of the icebath
// folder, each with its size and when it was written
func (l *Logs) Catalog(cfg *config.Config) []Log {
	mine, own := l.FolderOf(cfg.Profile()), l.Folder()
	keep := cfg.GetInt(logsconfig.Backups)
	var out []Log
	listed := map[string]bool{}
	add := func(file Log, always bool) {
		paths := file.Paths[:0:0]
		for _, at := range file.Paths {
			if !listed[at] && !slices.Contains(paths, at) {
				paths = append(paths, at)
			}
		}
		if len(paths) == 0 {
			return
		}
		file.Paths = paths
		measure(&file, keep)
		if !always && file.Written.IsZero() {
			return
		}
		for _, at := range paths {
			listed[at] = true
		}
		name := file.Name
		for i := 2; slices.ContainsFunc(out, func(f Log) bool { return strings.EqualFold(f.Name, file.Name) }); i++ {
			file.Name = name + "-" + strconv.Itoa(i)
		}
		out = append(out, file)
	}
	both := func(name string) []string { return []string{filepath.Join(mine, name), filepath.Join(own, name)} }
	add(Log{Name: "icebath", Title: "icebath", Paths: both(Main), Own: true}, true)
	add(Log{Name: "errors", Title: "Warnings and errors", Paths: both(Errors), Own: true}, true)
	for _, part := range cfg.GetStringSlice(logsconfig.Apart) {
		if part = strings.ToLower(strings.TrimSpace(part)); part != "" && !strings.ContainsAny(part, `/\.`) {
			add(Log{Name: part, Title: "Records of " + part, Paths: both(part + ".log"), Own: true}, false)
		}
	}
	add(Log{Name: "crash", Title: "Crash reports", Paths: []string{filepath.Join(own, Crashes)}}, false)
	for _, named := range l.Named(cfg) {
		add(Log{Name: nameOf(named.Path, mine, own), Title: named.Title, Paths: []string{named.Path}}, false)
	}
	for _, dir := range []string{mine, own} {
		for _, at := range loose(dir) {
			add(Log{Name: nameOf(at, mine, own), Title: filepath.Base(at), Paths: []string{at}}, false)
		}
	}
	return out
}

// Sets the size of the log, when it was last written and the files it turned over to that are kept
func measure(file *Log, keep int) {
	file.Size, file.Written, file.Older = 0, time.Time{}, 0
	for _, at := range file.Paths {
		if info, err := os.Stat(at); err == nil && info.Mode().IsRegular() {
			file.Size += info.Size()
			if info.ModTime().After(file.Written) {
				file.Written = info.ModTime()
			}
		}
		file.Older += len(logx.Older(at, keep))
	}
}

// Name a log is picked by: its path below the logs folder it is in without its ending, else its file name without it
func nameOf(path string, folders ...string) string {
	name := filepath.Base(path)
	for _, dir := range folders {
		if rel, err := filepath.Rel(dir, path); err == nil && !strings.HasPrefix(rel, "..") {
			name = filepath.ToSlash(rel)
			break
		}
	}
	return strings.TrimSuffix(strings.TrimSuffix(name, ".log"), ".jsonl")
}

// Logs of the logs folder and the folders in it that no feature names, every file but those turned over, the locks, the stamps of the
// processes running and what is kept of those that ended
func loose(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case entry.IsDir():
			if at != dir && (entry.Name() == runningFolder || strings.Count(strings.TrimPrefix(at, dir), string(filepath.Separator)) > 2) {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if entry.Type().IsRegular() && (strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".jsonl")) && !turned.MatchString(name) {
			out = append(out, at)
		}
		return nil
	})
	return out
}

// The log of the profile of the settings a person names: by its name or title in any case, its name with .log, or one of its paths
func (l *Logs) Find(cfg *config.Config, name string) (Log, bool) {
	name = strings.TrimSpace(name)
	for _, file := range l.Catalog(cfg) {
		if strings.EqualFold(file.Name, name) || strings.EqualFold(file.Name+".log", name) || strings.EqualFold(file.Title, name) ||
			slices.Contains(file.Paths, name) {
			return file, true
		}
	}
	return Log{}, false
}

// The log with only its files inside the folder of the profile of the settings, as read from elsewhere than this computer, measured again;
// false when none of them is
func Inside(cfg *config.Config, file Log) (Log, bool) {
	dir := cfg.ProfileDir(cfg.Profile())
	var paths []string
	for _, at := range file.Paths {
		if fsx.Inside(at, dir) {
			paths = append(paths, at)
		}
	}
	file.Paths = paths
	measure(&file, cfg.GetInt(logsconfig.Backups))
	return file, len(paths) > 0
}

// The files a log is read from, each after the files it turned over to that are kept, the oldest of those first
func (f Log) Every(keep int) []string {
	var out []string
	for _, at := range f.Paths {
		older := logx.Older(at, keep)
		slices.Reverse(older)
		out = append(append(out, older...), at)
	}
	return out
}
