package nemorelay

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type profileHost struct {
	runtimes *runtimes.Runtimes
}

// registerProfile registers cleanup for per-profile filtered plugins copies on profile delete and rename.
func registerProfile(registry *profile.Registry, rt *runtimes.Runtimes) {
	registry.Register(profileHost{runtimes: rt})
}

func (p profileHost) Delete(name string) error {
	return p.runtimes.DeleteProfile(name)
}

func (p profileHost) Move(old, renamed string) ([]string, error) {
	return nil, p.runtimes.MoveProfile(old, renamed)
}
