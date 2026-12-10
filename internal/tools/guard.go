package tools

import "github.com/nickheyer/icebath/v2/internal/config"

// Guard blocks other plugins from reading or writing credential stores and system files.
type Guard interface {
	// Unwritable returns a refusal or approval requirement for writing path, or "" if allowed.
	Unwritable(cfg *config.Config, path string) string
	// Unreadable returns a refusal reason for reading path, or "" if allowed.
	Unreadable(cfg *config.Config, path string) string
}

// Unwritable returns the first refusal from any registered Guard for writing path, or "" if allowed.
func (r *Registry) Unwritable(cfg *config.Config, path string) string {
	for _, registrant := range r.registrants {
		if guard, ok := registrant.(Guard); ok {
			if refusal := guard.Unwritable(cfg, path); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// Unreadable returns the first refusal from any registered Guard for reading path, or "" if allowed.
func (r *Registry) Unreadable(cfg *config.Config, path string) string {
	for _, registrant := range r.registrants {
		if guard, ok := registrant.(Guard); ok {
			if refusal := guard.Unreadable(cfg, path); refusal != "" {
				return refusal
			}
		}
	}
	return ""
}

// Guarded checks all Guards other than asker for a read or write on path and returns the first refusal, or "" if allowed.
// Used by registrants with their own path rules (such as file tools) to respect guards from other plugins.
func (r *Registry) Guarded(asker Registrant, cfg *config.Config, path string, write bool) string {
	for _, registrant := range r.registrants {
		guard, ok := registrant.(Guard)
		if !ok || registrant == asker {
			continue
		}
		refuses := guard.Unreadable
		if write {
			refuses = guard.Unwritable
		}
		if refusal := refuses(cfg, path); refusal != "" {
			return refusal
		}
	}
	return ""
}
