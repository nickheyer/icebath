package tools

import (
	"maps"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Tracker is implemented by registrants that record per-session file reads and writes (for detecting external or subagent edits).
type Tracker interface {
	// KnownReads returns sorted file paths read (in full or in part) during session.
	KnownReads(cfg *config.Config, session string) []string
	// WritesSince returns paths from paths (or all paths if nil) modified after since by sessions other than exclude,
	// keyed by the last writing session with sorted path slices.
	WritesSince(cfg *config.Config, exclude string, since time.Time, paths []string) map[string][]string
}

// KnownReads returns sorted deduplicated file paths read in session across all registered Trackers.
func (r *Registry) KnownReads(cfg *config.Config, session string) []string {
	seen := map[string]bool{}
	for _, registrant := range r.registrants {
		if tracker, ok := registrant.(Tracker); ok {
			for _, path := range tracker.KnownReads(cfg, session) {
				seen[path] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// WritesSince aggregates modified paths since since across all registered Trackers, keyed by writing session.
func (r *Registry) WritesSince(cfg *config.Config, exclude string, since time.Time, paths []string) map[string][]string {
	out := map[string][]string{}
	for _, registrant := range r.registrants {
		if tracker, ok := registrant.(Tracker); ok {
			for session, written := range tracker.WritesSince(cfg, exclude, since, paths) {
				for _, path := range written {
					if !slices.Contains(out[session], path) {
						out[session] = append(out[session], path)
					}
				}
			}
		}
	}
	for session := range out {
		slices.Sort(out[session])
	}
	return out
}
