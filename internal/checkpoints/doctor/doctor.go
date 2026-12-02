package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	checkpointsconfig "github.com/nickheyer/icebath/v2/internal/checkpoints/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct{}

// Registers the check of the store of the checkpoints /rollback restores
func Register(host *doctor.Doctor) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "checkpoints.store", Title: "Checkpoints", Area: doctor.AreaStorage, Order: 40, Limit: time.Minute, Run: store}}
}

// Whether the checkpoints of the profile stay within the size the settings give them, as alpha's doctor warned when they did not: the store
// is cleaned up on repair to the retention and the size of the settings, projects whose folder is gone going too
func store(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	s := checkpoints.Open(cfg)
	status := s.Status(ctx)
	if status.Footprint == "" {
		return nil, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Checkpoints take more room than their limit", Detail: strs.Size(float64(status.TotalBytes)),
		Fix: status.Footprint, Key: "footprint", Repair: func(context.Context) (string, error) {
			pruned, err := s.Prune(checkpoints.PruneOptions{Retention: cfg.GetDuration(checkpointsconfig.Retention), Orphans: true,
				MaxTotalMB: cfg.GetInt(checkpointsconfig.MaxTotalSize)})
			if err != nil {
				return "", err
			}
			return "Cleaned up the checkpoints, which freed " + strs.Size(float64(pruned.Freed)), nil
		}}}, nil
}
