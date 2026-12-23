package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct{}

// Register registers the checkpoint store health check.
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "checkpoints.store", Title: "Checkpoints", Area: doctor.AreaStorage, Order: 40, Limit: time.Minute, Run: store}}
}

// store checks whether checkpoint storage exceeds the configured limit and prunes stale projects on repair. Projects whose folder is gone
// keep their checkpoints until someone confirms them, because a folder looks gone while its drive is disconnected.
func store(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	s := checkpoints.Open(cfg)
	status := s.Status(ctx)
	if status.Footprint == "" {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Checkpoints exceed storage limit", Detail: strs.Size(float64(status.TotalBytes)),
		Fix: status.Footprint, Key: "footprint", Repair: func(context.Context) (string, error) {
			pruned, err := s.Prune(checkpoints.PruneOptions{Retention: cfg.GetDuration(checkpointsconfig.Retention),
				MaxTotalMB: cfg.GetInt(checkpointsconfig.MaxTotalSize)})
			if err != nil {
				return "", err
			}
			said := "Cleaned up checkpoints, freeing " + strs.Size(float64(pruned.Freed)) + "."
			if n := len(pruned.Missing); n > 0 {
				said += " " + strs.Capital(strs.Count(n, "project")) + " whose folder is gone kept their checkpoints. Review and delete them " +
					"with /checkpoints prune."
			}
			return said, nil
		}}}, nil
}
