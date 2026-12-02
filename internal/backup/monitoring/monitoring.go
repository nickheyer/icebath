package monitoring

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
)

// How often the backups are looked at for what changed
const look = time.Minute

// Kinds of event of the backups
const (
	taken  = "icebath.backup.taken"
	failed = "icebath.backup.failed"
)

type measures struct {
	backup *backup.Backup
}

// What the backups measure of themselves and tell of: how long ago the schedule took the last and whether it failed, when it takes the
// next, the archives and snapshots kept, and each backup of the schedule as it is taken or fails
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
		{Name: "icebath.backup.last", About: "Time since the schedule last took a backup, by what it took and whether it failed", Unit: "s",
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
		{Name: "icebath.backup.next", About: "Time until the schedule takes its next backup", Unit: "s", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				next, ok := m.backup.Next()
				if !ok {
					return nil
				}
				return []monitoring.Point{{Value: max(time.Until(next).Seconds(), 0)}}
			}},
		{Name: "icebath.backup.archives", About: "Backup archives kept", Unit: "{archive}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(len(archives(ctx)))}}
			}},
		{Name: "icebath.backup.archives.size", About: "Bytes the backup archives kept take", Unit: "By", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				var size int64
				for _, archive := range archives(ctx) {
					size += archive.Size
				}
				return []monitoring.Point{{Value: float64(size)}}
			}},
		{Name: "icebath.backup.snapshots", About: "Snapshots kept", Unit: "{snapshot}", Kind: monitoring.Gauge,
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
		{Name: taken, About: "The schedule took a backup", Severity: monitoring.Info, Labels: what},
		{Name: failed, About: "The schedule could not take a backup", Severity: monitoring.Error, Labels: what},
	}
}

// Looks at what the schedule took last every minute and tells of each backup since the last look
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
