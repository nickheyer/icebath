package profile

import (
	"slices"

	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
)

// Scope returns the only profile this process advertises, or empty when it lists every profile. A server started on a named profile
// with the isolated setting on lists just that profile in profile lists, completions and rosters. This is presentation, not a security
// boundary: requests that name another profile still reach it, and keeping profiles apart takes separate accounts or containers.
func (p *Profiles) Scope() string {
	self := p.Self()
	if self == nil || self.Process().Purpose != running.AsServer || !p.config.GetBool(profileconfig.Isolated) {
		return ""
	}
	if start := p.Start(); start != Default {
		return start
	}
	return ""
}

// Scoped returns names narrowed to Scope, or names unchanged when this process lists every profile.
func (p *Profiles) Scoped(names []string) []string {
	scope := p.Scope()
	if scope == "" {
		return names
	}
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name != scope })
}
