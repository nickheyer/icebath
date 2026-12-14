package shellhooks

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type profileHost struct {
	config *config.Config
	shell  *hooks.Registrant
}

func registerProfile(registry *profile.Registry, cfg *config.Config, shell *hooks.Registrant) {
	registry.Register(profileHost{config: cfg, shell: shell})
}

func (p profileHost) Stop(name string) error {
	p.shell.Evict(p.config, name, true)
	return nil
}

func (p profileHost) Delete(name string) error {
	p.shell.Evict(p.config, name, false)
	return nil
}

func (p profileHost) Move(old, _ string) ([]string, error) {
	p.shell.Evict(p.config, old, false)
	return nil, nil
}
