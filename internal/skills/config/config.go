package config

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

const (
	Key                = "skills"
	Disabled           = Key + ".disabled"
	PlatformDisabled   = Key + ".platform_disabled"
	ExternalDirs       = Key + ".external_dirs"
	CreateDir          = Key + ".create_dir"
	TrustedProjectDirs = Key + ".trusted_project_dirs"
	ProjectDiscovery   = Key + ".project_discovery"
	AutoLoad           = Key + ".auto_load"
	TemplateVars       = Key + ".template_vars"
	InlineShell        = Key + ".inline_shell"
	InlineShellTimeout = Key + ".inline_shell_timeout"
	LockHold           = Key + ".lock_hold"
	GuardAgentCreated  = Key + ".guard_agent_created"
	WriteApproval      = Key + ".write_approval"
	PendingExpiry      = Key + ".pending_expiry"
	Ledger             = Key + ".ledger"
	LedgerMaxBytes     = Key + ".ledger_max_bytes"
	BundlesDir         = Key + ".bundles_dir"
	Tier1Advisory      = Key + ".tier1_advisory"
	IndexDescLimit     = Key + ".index_desc_limit"
	// Tool calls between session reviews for a new skill (0 disables)
	CreationNudge = Key + ".creation_nudge_interval"
	// Section for declared skill config values, keyed by skill config name
	Values = Key + ".config"
	// Section for required skill environment variables, keyed by variable name
	Variables = Key + ".env"
)

// Values of LockHold: which of the commands icebath starts the operating system keeps from writing locked skills.
const (
	HoldAll  = "all"
	HoldSudo = "sudo"
	HoldOff  = "off"
)

// Hold returns the LockHold value of cfg, HoldAll when it is not one of the three.
func Hold(cfg *config.Config) string {
	if cfg != nil {
		if value := strings.ToLower(strings.TrimSpace(cfg.GetString(LockHold))); value == HoldSudo || value == HoldOff {
			return value
		}
	}
	return HoldAll
}

// Reports whether agent skill writes require user approval.
// Accepts a bool or trimmed case-insensitive "on", "true", "yes", "1", or "enabled"; any other value disables approval.
func Approval(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	switch value := cfg.Get(WriteApproval).(type) {
	case bool:
		return value
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "on", "true", "yes", "1", "enabled":
			return true
		}
	}
	return false
}

// Reports whether foreground agent skill writes are scanned and reverted when blocked (review writes are always guarded).
// Accepts trimmed case-insensitive "1", "true", "yes", or "on", or any other set truthy value.
func Guarded(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	value := cfg.Get(GuardAgentCreated)
	if text, ok := value.(string); ok {
		return config.Yes(text)
	}
	return config.Truthy(value)
}
