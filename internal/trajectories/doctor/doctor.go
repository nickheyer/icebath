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
		{Name: "trajectories.jobs", Title: "Trajectory compressions", Area: doctor.AreaStorage, Order: 71, Run: c.jobs},
	}
}

// folder checks whether the profile trajectories directory is writable.
func folder(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := trajectories.Folder(cfg)
	_, err := os.Stat(dir)
	if !trajectories.Saving(cfg) && os.IsNotExist(err) {
		return nil, nil
	}
	// If the target folder does not exist yet, check writability of its nearest existing ancestor.
	at := dir
	for os.IsNotExist(err) && filepath.Dir(at) != at {
		at = filepath.Dir(at)
		_, err = os.Stat(at)
	}
	probe, err := os.CreateTemp(at, ".probe-*")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Trajectories folder is not writable", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the icebath user, free disk space, or choose another Folder under " +
				"Trajectories in /settings.", Key: "unwritable"}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	return []doctor.Finding{{Status: doctor.Good, Text: "Trajectories folder is writable", Detail: dir}}, nil
}

// jobs reports interrupted or failed compression jobs.
func (c checks) jobs(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, job := range c.trajectories.Jobs(cfg) {
		id := job.ID
		switch job.State {
		case trajectories.Cut:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Compression " + id + " was interrupted", Detail: job.Input,
				Fix: "Resume it on the Trajectories screen, or run /trajectory continue " + id + ".", Key: "cut:" + id,
				Repair: func(context.Context) (string, error) {
					if _, err := c.trajectories.Continue(cfg, id); err != nil {
						return "", err
					}
					return "Resumed compression " + id + " from its last checkpoint.", nil
				}})
		case trajectories.Failed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Compression " + id + " failed", Detail: job.Reason,
				Fix: "Resolve the reported error, then resume on the Trajectories screen or run /trajectory continue " + id + ".",
				Key: "failed:" + id})
		}
	}
	return out, nil
}
