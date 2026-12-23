package server

import "github.com/lotekrelay/icebath/v2/internal/config"

// Managing is a registrant whose service manages settings that another feature declares. A plugin that serves the management screen of
// a core setting names itself here, so the core setting never names the plugin.
type Managing interface {
	// Manages returns the domain of each such setting by setting key.
	Manages() map[string]*config.Domain
}

// Managed collects what every Managing registrant manages. The first registrant to name a setting keeps it.
func (r *Registry) Managed() map[string]*config.Domain {
	all := map[string]*config.Domain{}
	for _, registrant := range r.registrants {
		managing, ok := registrant.(Managing)
		if !ok {
			continue
		}
		for key, domain := range managing.Manages() {
			if _, taken := all[key]; !taken {
				all[key] = domain
			}
		}
	}
	return all
}
