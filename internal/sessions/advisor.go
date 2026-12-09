package sessions

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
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

// What a word given to /autoprune asks for
type PruneAnswer int

const (
	// A word /autoprune does not take
	PruneUnknown PruneAnswer = iota
	// How automatic pruning stands
	PruneStatus
	PruneOn
	PruneOff
	// The low disk question put off for a week
	PruneLater
)

// What the word given to /autoprune asks for, in any case: nothing or status, on, enable or yes, off, disable or no, and later or snooze
func PruneWord(argument string) PruneAnswer {
	switch strings.ToLower(strings.TrimSpace(argument)) {
	case "", "status":
		return PruneStatus
	case "on", "enable", "yes":
		return PruneOn
	case "off", "disable", "no":
		return PruneOff
	case "later", "snooze":
		return PruneLater
	}
	return PruneUnknown
}

// Whether a disk is low: under 2 GiB free, or under a tenth of it free and under 20 GiB
func Low(free, total int64) bool {
	return total > 0 && (free < 2<<30 || free*100/total < 10 && free < 20<<30)
}

// Where automatic pruning stands: on or off, and whether the user chose that or it is the default
func AutoPruneState(cfg *config.Config) (bool, string) {
	_, setting, _ := cfg.Setting(sessionsconfig.AutoPrune)
	source := "default"
	switch from, _ := cfg.Source(setting); from {
	case config.FromFile:
		source = "your setting"
	case config.FromEnvironment:
		source = "your environment"
	case config.FromManaged:
		source = "your administrator"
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
	section, setting, _ := cfg.Setting(sessionsconfig.AutoPrune)
	_, every, _ := cfg.Setting(sessionsconfig.MinIntervalHours)
	retention := cfg.GetDuration(sessionsconfig.RetentionDays)
	keep := strs.Span(retention)
	lines := []string{
		fmt.Sprintf("The disk is low on space, with %s free of %s. Your saved sessions in %s take %s.", strs.Size(float64(free)),
			strs.Size(float64(total)), filepath.Base(stats.GetPath()), strs.Size(float64(stats.GetBytes()))),
		fmt.Sprintf("%s, under %s, is off. When on, the server deletes the sessions unused for more than %s when it starts and once per %s "+
			"while it runs, and keeps pinned ones and the ones running now.", setting.Title, section.Title, keep, every.Title),
	}
	reclaim, err := Reclaimable(ctx, store, time.Now().Add(-retention), stats.GetBytes())
	switch {
	case err != nil:
		lines = append(lines, "icebath could not read your saved sessions to tell how much deleting old ones would free.")
	default:
		count := int(reclaim.Prunable)
		switch {
		case reclaim.Total == 0:
			lines = append(lines, "Deleting old sessions would not help now, because there are none to delete. Something else is filling this disk.")
		case count == 0:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would not help now, because none of your %s is older than %s. Something else "+
				"is filling this disk.", strs.Count(int(reclaim.Total), "session"), keep))
		case reclaim.Bytes < 1<<30 && Low(free+reclaim.Bytes, total):
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free only about %s, from %s, which will not fix this disk on its own.",
				strs.Size(float64(reclaim.Bytes)), strs.Count(count, "session")))
		default:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free about %s, from %s out of %s.", strs.Size(float64(reclaim.Bytes)),
				strs.Number(float64(count)), strs.Count(int(reclaim.Total), "session")))
		}
		if count > 0 {
			lines = append(lines, "The space freed stays in the database file until you close the other icebath terminals and use Free space in /storage.")
		}
	}
	lines = append(lines, fmt.Sprintf("Type %sautoprune on to turn it on, %sautoprune off to keep everything and never be asked again, or "+
		"%sautoprune later to be asked again in a week.", prefix, prefix, prefix))
	return lines, true
}
