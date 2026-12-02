package status

import (
	"context"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	sessions *sessions.Sessions
}

func Register(host *status.Status, s *sessions.Sessions) {
	host.Register(report{sessions: s})
}

// The sessions of the profile in the full report: how many there are and where they came from, the store they are kept in with its file,
// size and the room left on its disk, the search index while it is rebuilt, automatic pruning, and the folder of its exports once there
// is one
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	store, err := r.sessions.Of(cfg)
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Can't be opened", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	stats, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	count := status.Row{Label: "Sessions", Value: strs.Count(int(stats.GetSessions()), "session") + " with " +
		strs.Count(int(stats.GetMessages()), "message")}
	for _, source := range stats.GetSources() {
		count.Rows = append(count.Rows, status.Row{Label: strs.Filled(source.GetSource(), "Unnamed"), Value: strs.Count(int(source.GetSessions()),
			"session")})
	}
	kept := status.Row{Label: "Session store", Value: cfg.GetString(sessionsconfig.Store), Mark: status.Good}
	if path := stats.GetPath(); path != "" {
		kept.Value += ", " + strs.Size(float64(stats.GetBytes())) + " in " + path
		if mode := stats.GetJournalMode(); mode != "" {
			kept.Rows = append(kept.Rows, status.Row{Label: "Journal", Value: mode})
		}
		if free, total, ok := fsx.Disk(filepath.Dir(path)); ok {
			disk := status.Row{Label: "Disk", Value: strs.Size(float64(free)) + " free of " + strs.Size(float64(total))}
			if sessions.Low(free, total) {
				disk.Mark = status.Warn
				disk.Notes = []string{"The disk of the session store is low on room. /autoprune removes old sessions."}
			}
			kept.Rows = append(kept.Rows, disk)
		}
	}
	if indexing := stats.GetIndexing(); indexing != nil {
		kept.Rows = append(kept.Rows, status.Row{Label: "Search index", Value: "Being rebuilt, " + strs.Number(float64(indexing.GetPercent())) +
			"% done", Mark: status.Warn})
	}
	prune := status.Row{Label: "Automatic pruning", Value: "Off", Mark: status.Off}
	on, source := sessions.AutoPruneState(cfg)
	if on {
		prune = status.Row{Label: "Automatic pruning", Value: "On"}
	}
	prune.Value += ", by " + source
	rows := []status.Row{count, kept, prune}
	// The store says nothing of the exports, which go to a folder of the profile as the sessions service names it
	if exports := export.Exports(cfg.ProfileDir(cfg.Profile())); fsx.IsDir(exports) {
		rows = append(rows, status.Row{Label: "Exports", Value: exports})
	}
	return []status.Section{{Name: status.Sessions, Rows: rows}}
}
