package sessions

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a "later" answer holds the low disk question off
const snoozeFor = 7 * 24 * time.Hour

// Holds the low disk question off for a week
func Snooze(cfg *config.Config) error {
	return cfg.Set(sessionsconfig.PruneAsk, Later(time.Now()))
}

// When the low disk question may be asked again once it is put off now, as the setting that holds it keeps it
func Later(now time.Time) string {
	return now.Add(snoozeFor).UTC().Format(time.RFC3339)
}

// Lets the low disk question be asked again
func Unsnooze(cfg *config.Config) error {
	if cfg.GetString(sessionsconfig.PruneAsk) == "" {
		return nil
	}
	return cfg.Set(sessionsconfig.PruneAsk, nil)
}

func snoozed(cfg *config.Config) bool {
	until, err := time.Parse(time.RFC3339, cfg.GetString(sessionsconfig.PruneAsk))
	return err == nil && time.Now().Before(until)
}

// Turns deleting old sessions on or off, the one way it changes: its row, /autoprune and the command line all end here. Choosing either
// way lets the low disk question be asked again should the choice change back
func SetAutoPrune(cfg *config.Config, value any) error {
	if err := cfg.Set(sessionsconfig.AutoPrune, value); err != nil {
		return err
	}
	return Unsnooze(cfg)
}

// Whether a disk is low: under 2 GiB free, or under a tenth of it free and under 20 GiB
func Low(free, total int64) bool {
	return total > 0 && (free < 2<<30 || free*100/total < 10 && free < 20<<30)
}

// Where automatic pruning stands: on or off, and whether the person chose that or it is the default
func AutoPruneState(cfg *config.Config) (bool, string) {
	_, setting, _ := cfg.Setting(sessionsconfig.AutoPrune)
	source := "default"
	switch from, _ := cfg.Source(setting); from {
	case config.FromFile:
		source = "your setting"
	case config.FromEnvironment:
		source = "your environment"
	}
	return cfg.GetBool(sessionsconfig.AutoPrune), source
}

// Disk the store is on, as the status of automatic pruning tells it
func DiskLine(ctx context.Context, store Store) string {
	stats, err := store.Stats(ctx, "")
	if err != nil || stats.GetPath() == "" {
		return ""
	}
	free, total, ok := fsx.Disk(filepath.Dir(stats.GetPath()))
	if !ok {
		return ""
	}
	line := fmt.Sprintf(" The file %s takes %s, and its disk has %s free of %s", filepath.Base(stats.GetPath()), strs.Size(float64(stats.GetBytes())),
		strs.Size(float64(free)), strs.Size(float64(total)))
	if Low(free, total) {
		line += ", which is low"
	}
	return line + "."
}

// Lines of the low disk question, the commands written with the prefix, and whether it should be asked: the disk is low, automatic pruning
// was never chosen either way, and it was not put off
func Advice(ctx context.Context, store Store, cfg *config.Config, prefix string) ([]string, bool) {
	stats, err := store.Stats(ctx, "")
	if err != nil || stats.GetPath() == "" {
		return nil, false
	}
	free, total, ok := fsx.Disk(filepath.Dir(stats.GetPath()))
	if _, source := AutoPruneState(cfg); !ok || !Low(free, total) || source != "default" || snoozed(cfg) {
		return nil, false
	}
	retention := cfg.GetDuration(sessionsconfig.RetentionDays)
	keep := strs.Span(retention)
	lines := []string{
		fmt.Sprintf("The disk is low on space, with %s free of %s. Your saved sessions in %s take %s.", strs.Size(float64(free)),
			strs.Size(float64(total)), filepath.Base(stats.GetPath()), strs.Size(float64(stats.GetBytes()))),
		fmt.Sprintf("Delete old sessions, an option of Session storage, is off. Turned on, it deletes the sessions unused for more than %s "+
			"each time the server starts, and keeps pinned and open ones.", keep),
	}
	cutoff := timestamppb.New(time.Now().Add(-retention))
	matches, err := store.Prune(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: cutoff}, DryRun: true})
	switch {
	case err != nil:
		lines = append(lines, "icebath could not read your saved sessions to tell how much deleting old ones would free.")
	default:
		var prunable int64
		for _, s := range matches.GetSessions() {
			prunable += s.GetMessages()
		}
		reclaim := int64(0)
		if stats.GetMessages() > 0 {
			reclaim = stats.GetBytes() * prunable / stats.GetMessages()
		}
		count := len(matches.GetSessions())
		switch {
		case stats.GetSessions() == 0:
			lines = append(lines, "Deleting old sessions would not help now, because there are none to delete. Something else is filling this disk.")
		case count == 0:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would not help now, because none of your %s is older than %s. Something else "+
				"is filling this disk.", strs.Count(int(stats.GetSessions()), "session"), keep))
		case reclaim < 1<<30 && Low(free+reclaim, total):
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free only about %s, from %s, which will not fix this disk on its own.",
				strs.Size(float64(reclaim)), strs.Count(count, "session")))
		default:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free about %s, from %s of your %s.", strs.Size(float64(reclaim)), strs.Number(float64(count)),
				strs.Count(int(stats.GetSessions()), "session")))
		}
		if count > 0 {
			lines = append(lines, "The space freed stays in the database file until you close the other icebath terminals and use Free space in /storage.")
		}
	}
	lines = append(lines, fmt.Sprintf("Type %sautoprune on to turn it on, %sautoprune off to keep everything and never be asked again, or "+
		"%sautoprune later to be asked again in a week.", prefix, prefix, prefix))
	return lines, true
}
