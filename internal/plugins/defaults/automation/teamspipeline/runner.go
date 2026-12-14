package teamspipeline

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type profileHost struct {
	teams *pipeline.Pipeline
}

func (p profileHost) Delete(name string) error {
	return p.teams.Stop(name)
}

func (p profileHost) Stop(name string) error {
	return p.teams.Stop(name)
}

func (p profileHost) Holds(name string) string {
	return p.teams.Holds(name)
}

// registerRunner registers the Teams pipeline as a runner service, profile stopper, and delivery source.
func registerRunner(registry *runner.Registry, teams *pipeline.Pipeline) {
	registry.Register(teams)
}

// registerProfile registers the Teams pipeline as a profile holder and stopper so active syncs block idle sleep and stop cleanly on profile move or delete.
func registerProfile(registry *profile.Registry, teams *pipeline.Pipeline) {
	registry.Register(profileHost{teams: teams})
}
