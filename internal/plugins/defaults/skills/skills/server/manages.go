package server

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
)

// Manages names this service as the one that turns skills on and off and trusts the projects that bring them.
func (s *service) Manages() map[string]*config.Domain {
	turned := &config.Domain{Domain: "skills", Service: skillsv1connect.SkillsServiceName, RPCs: []string{"List", "Toggle"}, Label: "Skills"}
	trusted := turned.Clone()
	trusted.RPCs = []string{"List", "Trust"}
	return map[string]*config.Domain{
		skillsconfig.Disabled:           turned,
		skillsconfig.PlatformDisabled:   turned,
		skillsconfig.TrustedProjectDirs: trusted,
	}
}
