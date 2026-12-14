package diskcleanup

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type profileHost struct {
	cleanup *cleanup.Cleanup
}

func registerProfile(registry *profile.Registry, tidy *cleanup.Cleanup) {
	registry.Register(profileHost{cleanup: tidy})
}

func (p profileHost) Stop(name string) error {
	return p.cleanup.Evict(name)
}

func (p profileHost) Delete(name string) error {
	return p.cleanup.Evict(name)
}

func (p profileHost) Move(old, _ string) ([]string, error) {
	return nil, p.cleanup.Evict(old)
}
