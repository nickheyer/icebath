package tools

import "github.com/nickheyer/icebath/v2/internal/config"

// Registrant that guards paths of this machine, which the tools of other plugins that write or read a file of the model's choosing ask too,
// such as text_to_speech writing its audio: the file tools' credential stores, system files and write safe root
type Guard interface {
	// Why a write to the path is refused or must be approved, empty when it may go ahead
	Unwritable(cfg *config.Config, path string) string
	// Why a read of the path is refused, empty when it may go ahead
	Unreadable(cfg *config.Config, path string) string
}

// Refusal of a write to the path by the first registrant that refuses it, empty when none does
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

// Refusal of a read of the path by the first registrant that refuses it, empty when none does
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

// Refusal of a write to the path, or of a read of it, by the first registrant other than the one asking that refuses it, empty when none
// does: what a registrant that guards paths by rules of its own for its own tools, such as the file tools, asks of the rest, so the file of
// a task board is as safe from write_file as from any other tool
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
