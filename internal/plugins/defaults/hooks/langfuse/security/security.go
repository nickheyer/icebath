package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register registers security checks for Langfuse trace export.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "langfuse.cleartext", Title: "Langfuse transport security", Run: cleartext},
		{Name: "langfuse.capture", Title: "Langfuse trace content", Run: capture},
		{Name: "langfuse.attribution", Title: "Langfuse user attribution", Run: attribution},
	}
}

// cleartext checks whether enabled Langfuse tracing uses unencrypted HTTP.
func cleartext(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || !security.Cleartext(target.Base) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Langfuse traces use unencrypted HTTP",
		About: "Langfuse project keys, session prompts, replies and tool results are sent to " + security.Shown(target.Shown) + " unencrypted. Anyone who intercepts them can read session content and submit traces as you.",
		Fix:   "Use an HTTPS URL in Langfuse settings or connect through an HTTPS proxy."}}, nil
}

// capture warns when full trace capture is enabled without redaction.
func capture(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || target.Capture != langfuseconfig.CaptureFull {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Langfuse traces export unmasked session text",
		About: "Passwords, third-party tokens, emails, phone numbers, memory, and file contents sent to models are exported unmasked to " +
			target.Shown + ", visible to anyone with access to the Langfuse project.",
		Fix:     "Set Content in Langfuse settings to Masked, or Metadata only for shared projects.",
		Repairs: "Sets Langfuse Content to Masked.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(langfuseconfig.Capture, langfuseconfig.CaptureSanitized); err != nil {
				return "", err
			}
			return "Set Langfuse Content to Masked.", nil
		}}}, nil
}

// attribution warns when chat sender user IDs are included in traces.
func attribution(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || !target.EndUser {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Langfuse traces include chat user IDs",
		About: "Traces of chat messages include the platform sender ID (such as a Telegram user ID or phone number) sent to " +
			target.Shown + ".",
		Fix:     "Disable Include user IDs in Langfuse settings unless per-user grouping is required.",
		Repairs: "Disables Include user IDs.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(langfuseconfig.EndUser, false); err != nil {
				return "", err
			}
			return "Disabled Include user IDs in Langfuse traces.", nil
		}}}, nil
}
