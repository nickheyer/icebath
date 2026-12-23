package status

import (
	"context"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	sessions *sessions.Sessions
}

func Register(host *status.Status, s *sessions.Sessions) status.Registrant {
	told := report{sessions: s}
	host.Register(told)
	return told
}

// plain sanitizes store or config strings for a safe single-line display.
func plain(text string) string {
	return strs.Line(safetext.CleanText(text))
}

// Sections returns the sessions status section for full status reports.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	store, err := r.sessions.Of(cfg)
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Cannot be opened", Mark: status.Bad,
			Notes: []string{strs.Full(plain(err.Error()))}}}}}
	}
	// A store backing off after failed opens is reported without another open attempt.
	if opener, ok := store.(sessions.Opener); ok {
		if opening := opener.Opening(); opening.Status == sessions.OpenUnavailable {
			value := "Unavailable, retrying in " + strs.Span(max(time.Until(opening.Retry), time.Second).Round(time.Second))
			return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: value, Mark: status.Bad,
				Notes: []string{strs.Full(plain(opening.Reason)), "Failed to open " + strs.Count(opening.Failures, "time") + " in a row."}}}}}
		}
	}
	stats, err := store.Stats(ctx, cfg.Profile())
	if err != nil {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Session store", Value: "Cannot be read", Mark: status.Bad,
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
				disk.Notes = []string{"Session store disk space is low. Run /autoprune to remove old sessions."}
			}
			kept.Rows = append(kept.Rows, disk)
		}
	}
	if indexing := stats.GetIndexing(); indexing != nil {
		kept.Rows = append(kept.Rows, status.Row{Label: "Search index", Value: "Rebuilding, " + strs.Number(float64(indexing.GetPercent())) +
			"% done", Mark: status.Warn})
	}
	// Run Probe before reading State so structural damage detected by the probe latches State.
	health := store.Health()
	probe := health.Probe(ctx)
	switch {
	case health.State() == sessions.StateCorrupt || probe.Detail == sessions.DetailCorrupt:
		kept.Mark = status.Bad
		kept.Rows = append(kept.Rows, status.Row{Label: "Health", Value: "Damaged", Mark: status.Bad,
			Notes: []string{"Session store has structural damage. Run /storage repair to fix it, which makes a backup first."}})
	case probe.Status != sessions.ProbeOK:
		unreadable := status.Row{Label: "Health", Value: "Unavailable", Mark: status.Warn}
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
	prune.Value += ", " + source
	rows := []status.Row{count, kept, prune}
	// Exports path is derived from profile layout rather than stored in the database.
	if exports := export.Exports(cfg.ProfileDir(cfg.Profile())); fsx.IsDir(exports) {
		rows = append(rows, status.Row{Label: "Exports", Value: exports})
	}
	return []status.Section{{Name: status.Sessions, Rows: rows}}
}
