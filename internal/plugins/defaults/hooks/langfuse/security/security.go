package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// What of the content of sessions leaves for Langfuse and how: keys and content in clear over the network, all of the text unmasked, and
// the ids of the people who write in chat apps
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "langfuse.cleartext", Title: "How traces reach Langfuse", Run: cleartext},
		{Name: "langfuse.capture", Title: "What traces carry", Run: capture},
		{Name: "langfuse.attribution", Title: "Whom traces name", Run: attribution},
	}
}

// Traces sent to a Langfuse of another computer over plain HTTP: the project's keys and the content of every session cross the network
// unencrypted
func cleartext(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || !security.Cleartext(target.Base) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Traces go to Langfuse over plain HTTP",
		About: "The keys of the Langfuse project and the prompts, replies and tool results of the sessions of this profile cross the network " +
			"to " + security.Shown(target.Shown) + " unencrypted, so anyone on the way can read them and send traces as you.",
		Fix: "Set Address under Langfuse in the settings to the https address of the Langfuse, or put it behind a proxy that adds HTTPS."}}, nil
}

// Traces that carry all the text of sessions, what memory and files put before the model among it, only the profile's own keys masked
func capture(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || target.Capture != langfuseconfig.CaptureFull {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Traces carry all the text of sessions unmasked",
		About: "Passwords, tokens of other services, emails and phone numbers that sessions read or write go to " + target.Shown +
			" as they are, and so does what memory and files put before the model. Anyone who sees the Langfuse project reads them.",
		Fix:     "Set Content under Langfuse in the settings to Masked, or to Sizes only for a project other people see.",
		Repairs: "Sets Content under Langfuse to Masked.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(langfuseconfig.Capture, langfuseconfig.CaptureSanitized); err != nil {
				return "", err
			}
			return "Traces carry masked text from now on.", nil
		}}}, nil
}

// Traces that name the person who wrote in a chat app by the id the app gives them, unmasked
func attribution(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || !target.EndUser {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Traces name the people who write in chat apps",
		About: "Each trace of a chat app message carries the id the app gives its writer, such as a Telegram user id or a phone number, to " +
			target.Shown + ", where it ties what they wrote to them.",
		Fix:     "Turn Name the sender off under Langfuse in the settings unless the project needs to tell people apart.",
		Repairs: "Turns Name the sender off.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(langfuseconfig.EndUser, false); err != nil {
				return "", err
			}
			return "Traces name no sender from now on.", nil
		}}}, nil
}
