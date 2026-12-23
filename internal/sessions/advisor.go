package sessions

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// snoozeFor is how long a "later" response suppresses the low-disk prompt.
const snoozeFor = 7 * 24 * time.Hour

// Snooze suppresses the low-disk prompt for one week.
func Snooze(cfg *config.Config) error {
	return cfg.Set(sessionsconfig.PruneAsk, Later(time.Now()))
}

// Later returns the RFC3339 timestamp when a snoozed low-disk prompt can reappear.
func Later(now time.Time) string {
	return now.Add(snoozeFor).UTC().Format(time.RFC3339)
}

// Unsnooze clears any active low-disk prompt snooze.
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

// SetAutoPrune updates AutoPrune and clears any low-disk prompt snooze.
func SetAutoPrune(cfg *config.Config, value any) error {
	if err := cfg.Set(sessionsconfig.AutoPrune, value); err != nil {
		return err
	}
	return Unsnooze(cfg)
}

// PruneAnswer represents a parsed /autoprune command argument.
type PruneAnswer int

const (
	// PruneUnknown indicates an unrecognized /autoprune argument.
	PruneUnknown PruneAnswer = iota
	// PruneStatus requests current auto-prune status.
	PruneStatus
	PruneOn
	PruneOff
	// PruneLater snoozes the low-disk prompt for one week.
	PruneLater
)

// PruneWord parses a case-insensitive /autoprune argument.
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

// Low reports whether free disk space is low (< 2 GiB free, or < 10% and < 20 GiB free).
func Low(free, total int64) bool {
	return total > 0 && (free < 2<<30 || free*100/total < 10 && free < 20<<30)
}

// AutoPruneState returns whether auto-pruning is enabled and its configuration source ("default", "your setting", "your environment", or "your administrator").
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

// DiskLine formats the database file size and free disk space sentence for /autoprune status.
func DiskLine(ctx context.Context, store Store) string {
	stats, err := store.Stats(ctx, "")
	if err != nil || stats.GetPath() == "" {
		return ""
	}
	free, total, ok := fsx.Disk(filepath.Dir(stats.GetPath()))
	if !ok {
		return ""
	}
	line := fmt.Sprintf(" The file %s uses %s on a disk with %s free of %s", filepath.Base(stats.GetPath()), strs.Size(float64(stats.GetBytes())),
		strs.Size(float64(free)), strs.Size(float64(total)))
	if Low(free, total) {
		line += ", which is low"
	}
	return line + "."
}

// Advice returns low-disk warning lines when disk space is low, auto-prune is still at its default, and the prompt is not snoozed.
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
	retention := cfg.GetDuration(sessionsconfig.RetentionDays)
	interval := cfg.GetDuration(sessionsconfig.MinIntervalHours)
	keep := strs.Span(retention)
	when := "at startup"
	if interval > 0 {
		when = fmt.Sprintf("at startup and once per %s while running", strs.Span(interval))
	}
	lines := []string{
		fmt.Sprintf("The disk is low on space, with %s free of %s. Your saved sessions in %s use %s.", strs.Size(float64(free)),
			strs.Size(float64(total)), filepath.Base(stats.GetPath()), strs.Size(float64(stats.GetBytes()))),
		fmt.Sprintf("%s, under %s, is off. When enabled, the server deletes sessions unused for more than %s %s, keeping pinned and active sessions.",
			setting.Title, section.Title, keep, when),
	}
	reclaim, err := Reclaimable(ctx, store, time.Now().Add(-retention), stats.GetBytes())
	switch {
	case err != nil:
		lines = append(lines, "icebath could not read your saved sessions to estimate how much space deleting old sessions would free.")
	default:
		count := int(reclaim.Prunable)
		switch {
		case reclaim.Total == 0:
			lines = append(lines, "Deleting old sessions would not help right now because there are none to delete. Something else is filling this disk.")
		case count == 0:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would not help right now because none of your %s is older than %s. Something else "+
				"is filling this disk.", strs.Count(int(reclaim.Total), "session"), keep))
		case reclaim.Bytes < 1<<30 && Low(free+reclaim.Bytes, total):
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free only about %s from %s, which will not resolve the low disk space on its own.",
				strs.Size(float64(reclaim.Bytes)), strs.Count(count, "session")))
		default:
			lines = append(lines, fmt.Sprintf("Deleting old sessions would free about %s from %s out of %s.", strs.Size(float64(reclaim.Bytes)),
				strs.Number(float64(count)), strs.Count(int(reclaim.Total), "session")))
		}
		if count > 0 {
			lines = append(lines, "Freed space remains inside the database file until you stop the other icebath processes that use it and run "+
				"/storage optimize.")
		}
	}
	lines = append(lines, fmt.Sprintf("Type %sautoprune on to enable it, %sautoprune off to keep everything and never be asked again, or "+
		"%sautoprune later to be asked again in a week.", prefix, prefix, prefix))
	return lines, true
}
