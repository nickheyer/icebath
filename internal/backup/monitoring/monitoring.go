package monitoring

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
)

// Polling interval for checking backup status.
const look = time.Minute

// Backup monitoring event names.
const (
	taken  = "icebath.backup.taken"
	failed = "icebath.backup.failed"
)

type measures struct {
	backup *backup.Backup
}

// Register registers backup metrics and events with the monitoring host.
func Register(host *monitoring.Monitoring, bk *backup.Backup) {
	host.Register(measures{backup: bk})
}

func (m measures) Metrics() []monitoring.Metric {
	archives := func(ctx context.Context) []backup.Archive {
		return monitoring.Shared(ctx, "backup.archives", func() []backup.Archive {
			kept, _ := m.backup.Archives()
			return kept
		})
	}
	return []monitoring.Metric{
		{Name: "icebath.backup.last", About: "Seconds since the last scheduled backup, labeled by type and failure status", Unit: "s",
			Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "what"}, {Name: "failed", Values: []string{"true", "false"}}},
			Read: func(context.Context) []monitoring.Point {
				last, ok := m.backup.Last()
				if !ok {
					return nil
				}
				failing := "false"
				if last.Failure != "" {
					failing = "true"
				}
				return []monitoring.Point{{Labels: map[string]string{"what": last.What, "failed": failing}, Value: time.Since(last.At).Seconds()}}
			}},
		{Name: "icebath.backup.next", About: "Seconds until the next scheduled backup", Unit: "s", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				next, ok := m.backup.Next()
				if !ok {
					return nil
				}
				return []monitoring.Point{{Value: max(time.Until(next).Seconds(), 0)}}
			}},
		{Name: "icebath.backup.archives", About: "Number of stored backup archives", Unit: "{archive}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(archives(ctx)))}}
			}},
		{Name: "icebath.backup.archives.size", About: "Total backup archive size in bytes", Unit: "By", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				var size int64
				for _, archive := range archives(ctx) {
					size += archive.Size
				}
				return []monitoring.Point{{Value: float64(size)}}
			}},
		{Name: "icebath.backup.snapshots", About: "Number of stored snapshots", Unit: "{snapshot}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				snapshots, err := m.backup.Snapshots()
				if err != nil {
					return nil
				}
				return []monitoring.Point{{Value: float64(len(snapshots))}}
			}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	what := []monitoring.Label{{Name: "what"}}
	return []monitoring.Happening{
		{Name: taken, About: "Scheduled backup completed", Severity: monitoring.Info, Labels: what},
		{Name: failed, About: "Scheduled backup failed", Severity: monitoring.Error, Labels: what},
	}
}

// Watch polls for newly completed scheduled backups every minute and emits events.
func (m measures) Watch(ctx context.Context, tell func(monitoring.Event)) {
	seen, first := time.Time{}, true
	for {
		if last, ok := m.backup.Last(); ok {
			if !first && last.At.After(seen) {
				event := monitoring.Event{Name: taken, Labels: map[string]string{"what": last.What}, At: last.At}
				if last.Failure != "" {
					event.Name, event.Cause = failed, monitoring.Classify(last.Failure)
				}
				tell(event)
			}
			seen = last.At
		}
		first = false
		timer := time.NewTimer(look)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
