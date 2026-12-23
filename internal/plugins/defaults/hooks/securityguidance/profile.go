package securityguidance

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type profileHost struct {
	guidance *guidance.Guidance
}

// registerProfile keeps the match counts of a profile with the profile when it is renamed or deleted.
func registerProfile(registry *profile.Registry, g *guidance.Guidance) {
	registry.Register(profileHost{guidance: g})
}

// Delete forgets the match counts of a deleted profile.
func (p profileHost) Delete(name string) error {
	p.guidance.Drop(name)
	return nil
}

// Move carries the match counts of a renamed profile over to its new name.
func (p profileHost) Move(old, renamed string) ([]string, error) {
	p.guidance.Move(old, renamed)
	return nil, nil
}
