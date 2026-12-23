package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
)

// Register adds security guidance settings to cfg, with rule options populated dynamically.
func Register(cfg *config.Config, rules func() []config.Option) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Security guidance",
		About: "Detect dangerous patterns in generated code",
		Group: config.GroupSafety,
		Order: 60,
		Domain: &config.Domain{
			Domain:  Key,
			Service: securityguidancev1connect.SecurityGuidanceServiceName,
			RPCs:    []string{"Status", "Watch", "Rule", "Scan", "Command"},
			Label:   "Security guidance",
		},
		Settings: []config.Setting{
			{Key: Enabled, Title: "Dangerous code", About: "Send guidance to the agent when it writes a known dangerous code pattern.",
				Help: "SECURITY_GUIDANCE_DISABLE=1 in the profile .env turns security guidance off regardless of this setting.", Default: true},
			{Key: Mode, Title: "Response", About: "How to handle edits containing dangerous patterns.",
				Help: "SECURITY_GUIDANCE_BLOCK=1 in the profile .env blocks all matching writes regardless of this setting.", Default: "warn",
				Options: config.Options(
					config.Option{Value: "warn", Title: "Warn", About: "Allow the write and send guidance"},
					config.Option{Value: "first", Title: "Block once", About: "Block the first matching write per file, then allow identical retries"},
					config.Option{Value: "block", Title: "Block", About: "Block every matching write and send guidance"},
				)},
			{Key: Repeat, Title: "Repeat warnings", About: "Warn on every match instead of once per file per session.",
				Default: false},
			{Key: RulesOff, Title: "Disabled rules", About: "Rules to exclude from checks.",
				Help: "/security-guidance rules lists every rule, and /security-guidance rule <name> on brings one back.", Default: []string{},
				Options: rules, Advanced: true},
			{Key: MaxSize, Title: "Scan size limit", About: "Skip scanning writes larger than this.", Default: 256 << 10,
				Counts: config.Bytes, Least: config.Num(1024), Advanced: true},
		},
	}})
}
