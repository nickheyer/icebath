package shellhooks

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type profileHost struct {
	config *config.Config
	shell  *hooks.Registrant
}

func registerProfile(registry *profile.Registry, cfg *config.Config, shell *hooks.Registrant) {
	registry.Register(profileHost{config: cfg, shell: shell})
}

func (p profileHost) Stop(name string) error {
	p.shell.Flush(p.config, name)
	return nil
}

func (p profileHost) Delete(name string) error {
	p.shell.Forget(p.config, name)
	return nil
}

func (p profileHost) Move(old, renamed string) ([]string, error) {
	return p.shell.Rename(p.config, old, renamed)
}
