package traces

import (
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Standing summarizes Langfuse configuration, runtime counters, and exporter status.
type Standing struct {
	Target
	Counts
	// Active traced turns, subagents, and helper calls across all profiles.
	Open int
	// True when the Langfuse exporter service is running.
	Running bool
}

// Standing returns the current Langfuse status for cfg.
func (t *Traces) Standing(cfg *config.Config) Standing {
	out := Standing{Target: Of(cfg), Counts: t.Counts(cfg.Profile()), Open: t.Open()}
	if t.runs != nil {
		for _, standing := range t.runs.Here() {
			if standing.Name == Name {
				out.Running = standing.Up
			}
		}
	}
	return out
}

// Carried returns a short description of the active capture mode.
func Carried(mode string) string {
	switch mode {
	case langfuseconfig.CaptureMetadata:
		return "types and sizes only, no text"
	case langfuseconfig.CaptureFull:
		return "full text, with only your own keys masked"
	}
	return "text with keys, passwords, emails, and phone numbers masked"
}

// Leaves returns a summary of data exported to Langfuse while enabled.
func Leaves(target Target) string {
	return "Session prompts, replies, tool calls, and results for this profile are exported to " + target.Shown +
		", containing " + Carried(target.Capture) + "."
}

// Switch enables or disables Langfuse trace export for cfg and returns a status summary.
func Switch(cfg *config.Config, on bool) (string, error) {
	if !on {
		if err := cfg.Set(langfuseconfig.Enabled, false); err != nil {
			return "", err
		}
		target := Of(cfg)
		return "Langfuse is disabled for profile " + cfg.Profile() + ". No further traces will be sent to " + target.Shown +
			"; previously exported traces remain in your Langfuse project.", nil
	}
	target := Of(cfg)
	switch {
	case target.Public == "" || target.Secret == "":
		return "", errors.New("Both Langfuse project keys are required before enabling trace export. Set the public and secret keys in " +
			"Langfuse settings first.")
	case len(target.Problems) > 0:
		return "", errors.New(target.Problems[0])
	}
	if err := cfg.Set(langfuseconfig.Enabled, true); err != nil {
		return "", err
	}
	target = Of(cfg)
	words := []string{"Langfuse is enabled for profile " + cfg.Profile() + ".", Leaves(target)}
	if !target.On {
		words = append(words, strs.Full(target.Off))
	}
	if target.Sample < 1 {
		words = append(words, "Sampling is active according to Sample rate.")
	}
	if target.EndUser {
		words = append(words, "Chat traces include unmasked platform sender IDs.")
	}
	return strings.Join(words, " "), nil
}
