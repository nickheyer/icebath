package doctor

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/remote"
)

// margin is how much longer the check may take than the wait it gives the saved server (remote.ReachWait), so a server that never
// answers is reported as unreachable rather than as a check that ran out of time.
const margin = 5 * time.Second

type checks struct {
	remote *remote.Remote
}

// Register adds the check that the server the clients of a profile use on this computer answers and accepts its password.
func Register(host *doctor.Doctor, rm *remote.Remote) {
	host.Register(checks{remote: rm})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	return []doctor.Check{{Name: "remote.server", Title: "Server for this profile", Area: doctor.AreaNetwork, Order: 20, Reach: doctor.Online,
		Limit: remote.ReachWait + margin, Run: c.server}}
}

// server checks that the saved server of the profile can be read, and that it answers and accepts its password within the wait a client
// gives it. A profile with no saved server has nothing to check.
func (c checks) server(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	profile := cfg.Profile()
	saved, err := c.remote.Saved(profile)
	if _, ok := errors.AsType[*remote.Unreadable](err); ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The saved server for this profile cannot be read", Detail: doctor.Said(err),
			Key: "unreadable", Fix: "Clear it with /server disconnect, then save the server again with /server connect.",
			Repair: func(context.Context) (string, error) {
				if err := c.remote.Save(profile, ""); err != nil {
					return "", err
				}
				return "Cleared the saved server, so the clients of " + profile + " connect to this server.", nil
			}}}, nil
	}
	if err != nil || saved == "" {
		return nil, err
	}
	err = c.remote.Reach(ctx, cfg, saved)
	if unreached, ok := errors.AsType[*remote.Unreached](err); ok {
		finding := doctor.Finding{Status: doctor.Fail, Text: "The server for this profile is unreachable", Detail: unreached.Error(),
			Key: "unreached", Fix: unreached.Fix()}
		if unreached.Rejected {
			finding.Text, finding.Key = "The server for this profile rejects its password", "rejected"
		}
		return []doctor.Finding{finding}, nil
	}
	if err != nil {
		return nil, err
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The server for this profile responds", Detail: remote.Address(saved)}}, nil
}
