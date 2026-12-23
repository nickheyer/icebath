package logs

import (
	"os"
	"slices"

	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// sweeper maps tracked log file paths to their last observed byte sizes.
type sweeper map[string]int64

// sweep rotates crash.log and any feature-owned logs that grew past the configured max size since the last check.
func (l *Logs) sweep(r *router, last sweeper) {
	s := r.settings.Load()
	// Logs written through long-lived file descriptors (Go runtime crash.log and feature-marked logs) must be rotated in place.
	held := map[string]bool{l.Path(Crashes): true}
	paths := []string{l.Path(Crashes)}
	for _, profile := range l.profiles() {
		for _, named := range l.Named(l.config.In(profile)) {
			if named.Held {
				held[named.Path] = true
			}
			if !slices.Contains(paths, named.Path) {
				paths = append(paths, named.Path)
			}
		}
	}
	for at := range last {
		if !slices.Contains(paths, at) {
			delete(last, at)
		}
	}
	for _, at := range paths {
		info, err := os.Stat(at)
		if err != nil || !info.Mode().IsRegular() {
			delete(last, at)
			continue
		}
		size, seen := last[at]
		last[at] = info.Size()
		if seen && info.Size() > size && info.Size() > s.size && logx.Trim(at, s.size, s.keep, held[at]) == nil {
			last[at] = 0
		}
	}
}

// profiles returns existing profile names in the icebath profiles directory.
func (l *Logs) profiles() []string {
	entries, err := os.ReadDir(l.config.ProfileDir(""))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if entry.IsDir() && l.config.Exists(entry.Name()) {
			out = append(out, entry.Name())
		}
	}
	return out
}
