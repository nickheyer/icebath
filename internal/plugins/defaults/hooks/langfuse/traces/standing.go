package traces

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Starting says how to start the export service.
const Starting = "Start it with /services up langfuse."

// Stopped warns that the export service is stopped while export is on, and says how to start it.
const Stopped = "The Langfuse export service is stopped. " + Starting

// Standing summarizes Langfuse configuration, runtime counters, and exporter status.
type Standing struct {
	Target
	Counts
	// Active traced turns, subagents, and helper calls of the profile.
	Open int
	// True when the Langfuse exporter service is running.
	Running bool
}

// Standing returns the current Langfuse status for cfg. Its warnings end with Stopped while export is on and the export service does not
// run.
func (t *Traces) Standing(cfg *config.Config) Standing {
	out := Standing{Target: Of(cfg), Counts: t.Counts(cfg.Profile()), Open: t.Open(cfg.Profile())}
	if t.runs != nil {
		for _, standing := range t.runs.Here() {
			if standing.Name == Name {
				out.Running = standing.Up
			}
		}
	}
	if out.On && !out.Running {
		out.Warnings = append(slices.Clone(out.Warnings), Stopped)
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

// Leaves returns what the profile sends off this computer and where: what is exported while export is on, what would be once it is
// enabled while it is disabled, and what would be once it resumes while it is enabled but paused.
func Leaves(target Target) string {
	what := "session prompts, replies, tool calls, and results for this profile are exported to " + target.Shown + ", containing " +
		Carried(target.Capture) + "."
	switch {
	case target.On:
		return strs.Capital(what)
	case !target.Enabled:
		return "When enabled, " + what
	}
	return "Export is paused, so nothing leaves this computer. Once it resumes, " + what
}

// Headline returns the short state of trace export for a person and how it reads at a glance.
func Headline(standing Standing) (string, status.Mark) {
	switch {
	case standing.On && standing.Keys:
		return "On (keys rejected)", status.Bad
	case standing.On && standing.Failure != "":
		return "On (export failing)", status.Warn
	case standing.On:
		return "On, exporting to " + standing.Shown, status.Good
	case standing.Enabled:
		return "On (export paused)", status.Warn
	}
	return "Off", status.Off
}

// Confirm returns the question a client asks before switching export to the other state: turning it on while it is disabled, or off
// while it is enabled.
func Confirm(target Target) string {
	if target.Enabled {
		return "Stop exporting traces for this profile to " + target.Shown + "?"
	}
	return "Send session prompts, replies, tool calls, and results for this profile to " + target.Shown + ", containing " +
		Carried(target.Capture) + "?"
}

// Said returns the status summary of trace export for a person, one sentence per line, as /langfuse status answers.
func Said(standing Standing) string {
	var lines []string
	if standing.On {
		lines = append(lines, "Langfuse is on. "+Leaves(standing.Target))
	} else {
		lines = append(lines, strings.TrimSpace("Langfuse is off. "+strs.Full(standing.Off)+" "+Leaves(standing.Target)))
	}
	for _, problem := range standing.Problems {
		lines = append(lines, "Problem: "+problem)
	}
	for _, warning := range standing.Warnings {
		lines = append(lines, "Note: "+warning)
	}
	if standing.Sent+standing.Refused+standing.Dropped > 0 || !standing.Tried.IsZero() {
		line := "Since startup: " + strs.Count(int(standing.Sent), "observation") + " exported"
		if standing.Refused > 0 {
			line += ", " + strs.Number(float64(standing.Refused)) + " rejected"
		}
		if standing.Dropped > 0 {
			line += ", " + strs.Number(float64(standing.Dropped)) + " dropped unsent"
		}
		if !standing.Last.IsZero() {
			line += ", last batch at " + standing.Last.Format(time.DateTime)
		}
		lines = append(lines, line+".")
	}
	if standing.Waiting+standing.Retrying+standing.Spooled > 0 {
		lines = append(lines, "Queued: "+strs.Count(standing.Waiting+standing.Retrying, "observation")+", "+
			strs.Count(standing.Spooled, "batch")+" spooled on disk.")
	}
	if standing.Failure != "" {
		lines = append(lines, "Last export error: "+strs.Full(standing.Failure))
	}
	return strings.Join(lines, "\n")
}

// Tested sends a test trace for cfg and returns whether Langfuse accepted it, what to tell a person, and the round-trip time.
func (t *Traces) Tested(ctx context.Context, cfg *config.Config) (bool, string, time.Duration) {
	took, err := t.Test(ctx, cfg)
	switch _, sent := errors.AsType[*refusal](err); {
	case err == nil:
		return true, "Langfuse at " + Of(cfg).Shown + " accepted a test trace in " + strs.Span(took) +
			". Look for \"icebath connection test\" in your project traces.", took
	case sent:
		return false, "Langfuse did not accept the test trace. " + strs.Full(err.Error()), took
	}
	return false, strs.Full(err.Error()), took
}

// Flushed exports every queued and retrying observation of profile at once and returns what to tell a person, and whether the export
// failed.
func (t *Traces) Flushed(ctx context.Context, profile string) (string, bool) {
	sent, err := t.Send(ctx, profile)
	said := "Exported " + strs.Count(sent, "observation") + " to Langfuse."
	switch {
	case err != nil && sent == 0:
		return strs.Full(err.Error()), true
	case err != nil:
		return said + " " + strs.Full(err.Error()), true
	case sent == 0:
		return "No traces were queued for export.", false
	}
	return said, false
}

// Switch enables or disables Langfuse trace export for cfg and returns a status summary.
func Switch(cfg *config.Config, on bool) (string, error) {
	if !on {
		if err := cfg.Set(langfuseconfig.Enabled, false); err != nil {
			return "", err
		}
		target := Of(cfg)
		return "Langfuse is disabled for profile " + cfg.Profile() + ". No further traces are sent to " + target.Shown +
			", and traces already exported stay in your Langfuse project.", nil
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
		words = append(words, "Chat traces include unmasked chat app sender IDs.")
	}
	return strings.Join(words, " "), nil
}
