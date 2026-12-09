package config

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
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
	GuardAgentCreated  = Key + ".guard_agent_created"
	WriteApproval      = Key + ".write_approval"
	PendingExpiry      = Key + ".pending_expiry"
	Ledger             = Key + ".ledger"
	LedgerMaxBytes     = Key + ".ledger_max_bytes"
	BundlesDir         = Key + ".bundles_dir"
	Tier1Advisory      = Key + ".tier1_advisory"
	IndexDescLimit     = Key + ".index_desc_limit"
	// Tool calls between reviews of the session for a skill to write, 0 for none
	CreationNudge = Key + ".creation_nudge_interval"
	// Section of the values skills declare they read, one setting each by the key the skill names
	Values = Key + ".config"
	// Section of the environment variables skills need, one secret setting each by the variable's name
	Variables = Key + ".env"
)

// Whether the agent's writes of skills wait for the user's approval: the setting as a bool, or as the text on, true, yes, 1 or enabled in
// any case with spaces around it. Anything else leaves them free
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

// Whether each write of a skill the agent makes in the foreground is scanned and undone when the scan blocks it, as a review's always is:
// the setting as the text 1, true, yes or on in any case with spaces around it, or any other value that counts as given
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
