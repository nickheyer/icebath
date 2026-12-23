package tools

import "github.com/lotekrelay/icebath/v2/internal/config"

// Guard blocks other plugins from reading or writing credential stores and system files.
type Guard interface {
	// Unwritable returns the reason no writer may write path, or "" if allowed.
	Unwritable(cfg *config.Config, path string) string
	// Unreadable returns a refusal reason for reading path, or "" if allowed.
	Unreadable(cfg *config.Config, path string) string
}

// Approving is an optional registrant interface identifying file writes that require interactive user approval.
// Unwritable blocks a path unconditionally, while Approval marks paths that may be edited after user confirmation.
type Approving interface {
	// Approval returns the approval risk key and file category noun (completing "the <noun>"), or ("", "") when no approval is needed.
	Approval(cfg *config.Config, path string) (risk, noun string)
}

// Unwritable returns the first refusal from any registered Guard for writing path, or "" if allowed.
// Interactive user actions and callers that prompt through Approval check Unwritable, while non-interactive writers use Unprompted.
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

// Approval returns the first approval any registrant requires before path is written: the risk key to ask under and the kind of file
// path is, or "" for both when no approval is needed.
func (r *Registry) Approval(cfg *config.Config, path string) (risk, noun string) {
	for _, registrant := range r.registrants {
		if approving, ok := registrant.(Approving); ok {
			if risk, noun := approving.Approval(cfg, path); risk != "" {
				return risk, noun
			}
		}
	}
	return "", ""
}

// Unprompted returns a refusal reason for a non-interactive writer attempting to write path, or "" if allowed.
// Rejects both hard Guard refusals and paths requiring interactive approval.
func (r *Registry) Unprompted(cfg *config.Config, path string) string {
	if refusal := r.Unwritable(cfg, path); refusal != "" {
		return refusal
	}
	if risk, noun := r.Approval(cfg, path); risk != "" {
		return "Write denied: the " + noun + " '" + path + "' requires interactive approval, which is unavailable here. Choose another path."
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
