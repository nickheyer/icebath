package logs

import (
	"os"
	"slices"

	"github.com/nickheyer/icebath/v2/pkg/logx"
)

// Sizes the files the sweep looks at had at its last look, by path
type sweeper map[string]int64

// Turns over the crash reports and every log file a feature of any profile keeps that grew past the size the settings give since the last
// look: a file a program outside icebath writes, such as a child that outlives it, stays within the size this way, copied aside and
// emptied as it goes on writing, while a report written once never grows and is never cut
func (l *Logs) sweep(r *router, last sweeper) {
	s := r.settings.Load()
	paths := []string{l.Path(Crashes)}
	for _, profile := range l.profiles() {
		for _, named := range l.Named(l.config.In(profile)) {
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
		if seen && info.Size() > size && info.Size() > s.size && logx.Trim(at, s.size, s.keep) == nil {
			last[at] = 0
		}
	}
}

// Names of the profiles of the icebath folder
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
