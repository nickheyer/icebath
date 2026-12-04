package doctor

import (
	"context"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
)

type checks struct {
	trajectories *trajectories.Trajectories
}

func Register(host *doctor.Doctor, tj *trajectories.Trajectories) {
	host.Register(checks{trajectories: tj})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "trajectories.folder", Title: "Trajectories", Area: doctor.AreaStorage, Order: 70, Run: folder},
		{Name: "trajectories.jobs", Title: "Compressions of trajectories", Area: doctor.AreaStorage, Order: 71, Run: c.jobs},
	}
}

// Whether the folder the trajectories of the profile go to takes writes, while sessions are saved or it holds some
func folder(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := trajectories.Folder(cfg)
	_, err := os.Stat(dir)
	if !trajectories.Saving(cfg) && os.IsNotExist(err) {
		return nil, nil
	}
	// A folder not made yet is made in the nearest folder above it that is there, which then must take writes
	at := dir
	for os.IsNotExist(err) && filepath.Dir(at) != at {
		at = filepath.Dir(at)
		_, err = os.Stat(at)
	}
	probe, err := os.CreateTemp(at, ".probe-*")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of the trajectories takes no writes", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the user icebath runs as, free some disk space, or choose another Folder under " +
				"Trajectories in /settings.", Key: "unwritable"}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	return []doctor.Finding{{Status: doctor.Good, Text: "The folder of the trajectories takes writes", Detail: dir}}, nil
}

// Compressions that were going on when the icebath that ran them ended, which go on where they were, and those that failed
func (c checks) jobs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, job := range c.trajectories.Jobs(cfg) {
		id := job.ID
		switch job.State {
		case trajectories.Cut:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The compression " + id + " was cut short", Detail: job.Input,
				Fix: "Continue it on the Trajectories screen, or with /trajectory continue " + id + ".", Key: "cut:" + id,
				Repair: func(context.Context) (string, error) {
					if _, err := c.trajectories.Continue(cfg, id); err != nil {
						return "", err
					}
					return "The compression " + id + " resumed from its last checkpoint.", nil
				}})
		case trajectories.Failed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The compression " + id + " failed", Detail: job.Reason,
				Fix: "Resolve the reported error, then resume on the Trajectories screen or with /trajectory continue " + id + ".",
				Key: "failed:" + id})
		}
	}
	return out, nil
}
