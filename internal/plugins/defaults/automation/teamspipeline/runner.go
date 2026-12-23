package teamspipeline

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type profileHost struct {
	teams *pipeline.Pipeline
}

// Pipeline state lives in the profile folder that the delete removes.
func (profileHost) Delete(string) error {
	return nil
}

func (p profileHost) Holds(name string) string {
	return p.teams.Holds(name)
}

// registerRunner registers the Teams pipeline as a runner service, profile stopper, and delivery source.
func registerRunner(registry *runner.Registry, teams *pipeline.Pipeline) {
	registry.Register(teams)
}

// registerProfile registers the Teams pipeline as a profile holder so active syncs block idle sleep and profile changes.
func registerProfile(registry *profile.Registry, teams *pipeline.Pipeline) {
	registry.Register(profileHost{teams: teams})
}
