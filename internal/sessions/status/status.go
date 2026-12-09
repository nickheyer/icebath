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
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type report struct {
	sessions *sessions.Sessions
}

func Register(host *status.Status, s *sessions.Sessions) {
	host.Register(report{sessions: s})
}

// plain returns text from the store or the settings as one line that is safe to show. term.SanitizeDisplay removes the escape sequences
// and control characters that could clear the screen or hide a line, term.StripToolMetadata removes the bidi controls that would turn the
// text around and the TAG characters a terminal never shows, and every run of spaces and line breaks becomes one space.
func plain(text string) string {
	return strs.Line(term.StripToolMetadata(term.SanitizeDisplay(text)))
}

// The sessions of the profile in the full report: how many there are and where they came from, the store they are kept in with its file,
// size and the room left on its disk, its health when it is damaged or can't be read, the search index while it is rebuilt, automatic
// pruning, and the folder of its exports once there is one
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	store, err := r.sessions.Of(cfg)
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Can't be opened", Mark: status.Bad,
			Notes: []string{strs.Full(plain(err.Error()))}}}}}
	}
	stats, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(plain(err.Error()))}}}}}
	}
	count := status.Row{Label: "Sessions", Value: strs.Count(int(stats.GetSessions()), "session") + " with " +
		strs.Count(int(stats.GetMessages()), "message")}
	for _, source := range stats.GetSources() {
		count.Rows = append(count.Rows, status.Row{Label: plain(source.GetSource()), Value: strs.Count(int(source.GetSessions()),
			"session")})
	}
	kept := status.Row{Label: "Session store", Value: plain(cfg.GetString(sessionsconfig.Store)), Mark: status.Good}
	if path := stats.GetPath(); path != "" {
		kept.Value += ", " + strs.Size(float64(stats.GetBytes())) + " in " + plain(path)
		if mode := plain(stats.GetJournalMode()); mode != "" {
			kept.Rows = append(kept.Rows, status.Row{Label: "Journal", Value: mode})
		}
		if free, total, ok := fsx.Disk(filepath.Dir(path)); ok {
			disk := status.Row{Label: "Disk", Value: strs.Size(float64(free)) + " free of " + strs.Size(float64(total))}
			if sessions.Low(free, total) {
				disk.Mark = status.Warn
				disk.Notes = []string{"The session store's disk is low on space. /autoprune removes old sessions."}
			}
			kept.Rows = append(kept.Rows, disk)
		}
	}
	if indexing := stats.GetIndexing(); indexing != nil {
		kept.Rows = append(kept.Rows, status.Row{Label: "Search index", Value: "Being rebuilt, " + strs.Number(float64(indexing.GetPercent())) +
			"% done", Mark: status.Warn})
	}
	// The probe runs before the state is read, because a probe that meets structural damage latches the state
	health := store.Health()
	probe := health.Probe(ctx)
	switch {
	case health.State() == sessions.StateCorrupt || probe.Detail == sessions.DetailCorrupt:
		kept.Mark = status.Bad
		kept.Rows = append(kept.Rows, status.Row{Label: "Health", Value: "Damaged", Mark: status.Bad,
			Notes: []string{"The session store has structural damage. Run icebath sessions repair to fix it, which makes a backup first."}})
	case probe.Status != sessions.ProbeOK:
		unreadable := status.Row{Label: "Health", Value: "Can't be read right now", Mark: status.Warn}
		if detail := plain(probe.Detail); detail != "" {
			unreadable.Value += ", " + detail
		}
		kept.Mark = status.Warn
		kept.Rows = append(kept.Rows, unreadable)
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
