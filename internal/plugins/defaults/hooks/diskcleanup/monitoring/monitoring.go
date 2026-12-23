package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type measures struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
}

// Register registers disk-cleanup metrics per profile.
func Register(registry *monitoring.Registry, cfg *config.Config, c *cleanup.Cleanup) {
	registry.Register(measures{config: cfg, cleanup: c})
}

// records loads non-empty disk-cleanup records across profiles once per scrape.
func (m measures) records(ctx context.Context) map[string]cleanup.Record {
	return monitoring.Shared(ctx, "disk_cleanup.records", func() map[string]cleanup.Record {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		out := map[string]cleanup.Record{}
		for _, name := range names {
			if record, err := m.cleanup.Load(m.config.In(name)); err == nil && (len(record.Entries) > 0 || record.Deleted > 0) {
				out[name] = record
			}
		}
		return out
	})
}

// each builds a metric reader that extracts one value per profile record.
func (m measures) each(read func(cleanup.Record) float64) func(context.Context) []monitoring.Point {
	return func(ctx context.Context) []monitoring.Point {
		var out []monitoring.Point
		for name, record := range m.records(ctx) {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: read(record)})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "profile", Opaque: true}}
	return []monitoring.Metric{
		{Name: "icebath.disk_cleanup.tracked", About: "Tracked paths per profile", Unit: "{path}", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(r cleanup.Record) float64 { return float64(len(r.Entries)) })},
		{Name: "icebath.disk_cleanup.tracked_bytes", About: "Bytes used by tracked paths per profile", Unit: "By", Kind: monitoring.Gauge,
			Labels: labels, Read: m.each(func(r cleanup.Record) float64 {
				var total int64
				for _, entry := range r.Entries {
					total += entry.Size
				}
				return float64(total)
			})},
		{Name: "icebath.disk_cleanup.deleted", About: "Total paths deleted by disk cleanup", Unit: "{path}", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(r cleanup.Record) float64 { return float64(r.Deleted) })},
		{Name: "icebath.disk_cleanup.freed", About: "Total bytes freed by disk cleanup", Unit: "By", Kind: monitoring.Counter, Labels: labels,
			Read: m.each(func(r cleanup.Record) float64 { return float64(r.Freed) })},
	}
}
