package traces

import (
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	langfuseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the traces of one profile stand: where they go and with what, how sending went, and what is open and waiting in this icebath
type Standing struct {
	Target
	Counts
	// Turns, subagents and helper calls open in this icebath, of every profile
	Open int
	// The service that sends them runs in this icebath
	Running bool
}

// How the traces of the profile stand now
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

// What the traces carry of what sessions say, in words a person reads
func Carried(mode string) string {
	switch mode {
	case langfuseconfig.CaptureMetadata:
		return "the kind and size of what they say, and none of its text"
	case langfuseconfig.CaptureFull:
		return "all they say, only your own keys masked"
	}
	return "what they say, with keys, passwords, emails and phone numbers masked"
}

// What leaves this computer while the profile sends traces, and to where, as one sentence
func Leaves(target Target) string {
	return "The prompts, replies, tool calls and their results of the sessions of this profile leave this computer for " + target.Shown +
		", carrying " + Carried(target.Capture) + "."
}

// Turns sending on or off for the profile: on only once both keys are set and read as keys, the words then saying what leaves and to where;
// off at once, saying that what was sent stays in the project
func Switch(cfg *config.Config, on bool) (string, error) {
	if !on {
		if err := cfg.Set(langfuseconfig.Enabled, false); err != nil {
			return "", err
		}
		target := Of(cfg)
		return "Langfuse is off for the profile " + cfg.Profile() + ". Nothing more leaves for " + target.Shown + ", and the traces sent " +
			"already stay in your Langfuse project.", nil
	}
	target := Of(cfg)
	switch {
	case target.Public == "" || target.Secret == "":
		return "", errors.New("Both keys of the Langfuse project are needed before traces can be sent. Set the public key and the secret " +
			"key under Langfuse in the settings, then turn it on.")
	case len(target.Problems) > 0:
		return "", errors.New(target.Problems[0])
	}
	if err := cfg.Set(langfuseconfig.Enabled, true); err != nil {
		return "", err
	}
	target = Of(cfg)
	words := []string{"Langfuse is on for the profile " + cfg.Profile() + ".", Leaves(target)}
	if !target.On {
		words = append(words, strs.Full(target.Off))
	}
	if target.Sample < 1 {
		words = append(words, "Only some of the messages answered are traced, as Share traced says.")
	}
	if target.EndUser {
		words = append(words, "The traces of chat apps name the person who wrote, by the id the app gives them.")
	}
	return strings.Join(words, " "), nil
}
