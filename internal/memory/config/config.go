package config

import (
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
)

const (
	Key = "memory"
	// Built-in note files (MEMORY.md and USER.md) enablement and character limits.
	MemoryEnabled = Key + ".memory_enabled"
	UserEnabled   = Key + ".user_profile_enabled"
	MemoryLimit   = Key + ".memory_char_limit"
	UserLimit     = Key + ".user_char_limit"
	// External memory service name used alongside built-in notes, or "" when disabled.
	Service = Key + ".service"
	// WriteApproval requires confirmation before note writes, and PendingExpiry sets how long staged writes wait.
	WriteApproval = Key + ".write_approval"
	PendingExpiry = Key + ".pending_expiry"
	// NudgeInterval sets turns between automatic memory reviews (0 disables).
	NudgeInterval = Key + ".nudge_interval"
	// Notices controls review notification verbosity: on, verbose, or off.
	Notices = Key + ".notices"
	// RecallTimeout caps how long an external service recall may take before skipping it for the turn.
	RecallTimeout = Key + ".recall_timeout"
	// PrefetchSpill writes large external recalls to a file the agent can read.
	PrefetchSpill = Key + ".prefetch_spill_enabled"
)

// Section returns the config key prefix for an external memory service (memory.<name>).
func Section(name string) string { return Key + "." + name }

// approvalWords lists case-insensitive string values accepted as true for memory.write_approval.
var approvalWords = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"on": true, "true": true, "yes": true, "1": true, "enabled": true}
})

// Approval reports whether memory.write_approval is enabled from boolean or string values.
func Approval(cfg *config.Config) bool {
	switch value := cfg.Get(WriteApproval).(type) {
	case bool:
		return value
	case string:
		return approvalWords()[strings.ToLower(strings.TrimSpace(value))]
	}
	return false
}

// Values for memory.notices.
const (
	NoticesOn      = "on"
	NoticesVerbose = "verbose"
	NoticesOff     = "off"
)

// ReviewTask is the auxiliary task name for background memory reviews.
const ReviewTask = "background_review"

// RewriteTask and RewriteEnabled identify the auxiliary query-rewrite task under auxiliary.memory_query_rewrite.
const (
	RewriteTask    = "memory_query_rewrite"
	RewriteEnabled = "enabled"
)

// RewriteTimeout is the default timeout in seconds for memory query rewriting.
const RewriteTimeout = 8

// Setting keys under auxiliary.background_review.
const (
	// ReviewEnabled toggles automatic background reviews.
	ReviewEnabled = "enabled"
	// ReviewDefer controls whether reviews wait until the session is idle: auto or never.
	ReviewDefer = "defer"
	// ReviewDeferAge caps how long a deferred review waits before starting anyway.
	ReviewDeferAge = "defer_max_age_s"
	// ReviewExtraTools lists additional tools allowed during background reviews.
	ReviewExtraTools = "extra_tools"
	// ReviewBudget caps total input tokens per review (0 defaults to 75% of the model context window).
	ReviewBudget = "max_input_tokens"
)

// Values for auxiliary.background_review.defer.
const (
	DeferAuto  = "auto"
	DeferNever = "never"
)
