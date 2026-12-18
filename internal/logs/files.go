package logs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	logsconfig "github.com/nickheyer/icebath/v2/internal/logs/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// Log describes a readable log target, either an icebath log spanning profile and shared folders or a feature log.
type Log struct {
	// Name uniquely identifies the log within a profile (for example "icebath", "errors", or "tool_calls").
	Name  string
	Title string
	// Paths lists the underlying files read together as one logical log.
	Paths []string
	// Own is true for structured JSON logs written by icebath itself.
	Own bool
	// Size is the current total bytes across Paths, Written is the newest non-empty write time, and Older is the retained rotated file count.
	Size    int64
	Written time.Time
	Older   int
}

// turned matches rotated log filenames such as foo.log.1.
var turned = lazyRegexp(`\.log\.\d+$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Catalog returns all available logs for the active profile in cfg: icebath logs, component logs, crash reports, feature logs, and any
// remaining .log or .jsonl files in the profile or shared logs folders.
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
		for _, at := range paths {
			listed[at] = true
		}
		measure(&file, keep)
		if !always && file.Written.IsZero() {
			return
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
			add(Log{Name: part, Title: part + " records", Paths: both(part + ".log"), Own: true}, false)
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

// measure computes total size, latest non-empty modification time, and rotated file count across file.Paths.
func measure(file *Log, keep int) {
	file.Size, file.Written, file.Older = 0, time.Time{}, 0
	for _, at := range file.Paths {
		if info, err := os.Stat(at); err == nil && info.Mode().IsRegular() {
			file.Size += info.Size()
			if info.Size() > 0 && info.ModTime().After(file.Written) {
				file.Written = info.ModTime()
			}
		}
		older := logx.Older(at, keep)
		file.Older += len(older)
		for _, path := range older {
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.ModTime().After(file.Written) {
				file.Written = info.ModTime()
			}
		}
	}
}

// nameOf returns the relative log identifier under the first matching folder, or the base filename without extension.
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

// loose discovers uncataloged .log and .jsonl files under dir, excluding rotated files.
func loose(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(at string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case entry.IsDir():
			if at != dir && strings.Count(strings.TrimPrefix(at, dir), string(filepath.Separator)) > 2 {
				return filepath.SkipDir
			}
			return nil
		}
		name := entry.Name()
		if entry.Type().IsRegular() && (strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".jsonl")) && !turned().MatchString(name) {
			out = append(out, at)
		}
		return nil
	})
	return out
}

// Find looks up a log by case-insensitive name, name.log, title, or file path.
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

// Inside filters file.Paths to files inside the active profile folder (for remote access) and re-measures the log.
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

// Every returns all file paths for f including up to keep rotated backups, ordered oldest to newest.
func (f Log) Every(keep int) []string {
	var out []string
	for _, at := range f.Paths {
		older := logx.Older(at, keep)
		slices.Reverse(older)
		out = append(append(out, older...), at)
	}
	return out
}
