// Package describe writes profile descriptions with a helper model, so orchestrators that route work between profiles know what each
// one is good at.
package describe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// mostSkills caps the skill names sent to the helper model, so profiles with hundreds of skills keep the prompt bounded.
const mostSkills = 60

// mostRunes is the longest description stored.
const mostRunes = 280

// answerTokens bounds the helper model's answer.
const answerTokens = 400

// temperature keeps descriptions concrete while allowing some variety in wording.
const temperature = 0.3

const system = `You describe agent profiles for an orchestrator that routes work between them.

A user runs several profiles: separate agent identities, each with its own skills, model and settings. The orchestrator sends each task
to the profile that fits it best, so every profile needs a short, concrete description of what it is good at.

You are given a profile's name, its model and provider, and the names of its installed skills (a strong signal of its role).

Answer with one JSON object with exactly one key:

  {"description": "<one or two sentences, plain prose, no preamble>"}

Rules:
  - The orchestrator reads the description to decide whether to route a task here. Lead with the profile's strongest capability.
  - Stay concrete. Bad: "an agent that helps users." Good: "Reads and changes Go codebases: runs tests, refactors packages, opens pull
    requests."
  - One or two sentences, at most 280 characters.
  - Never invent capabilities the skills do not suggest.
  - Never narrate that this is a profile or an agent.
  - No code fences, no preamble, no closing remarks. Output only JSON.`

// Outcome is the result of describing one profile.
type Outcome struct {
	Profile     string
	OK          bool
	Description string
	// Reason says why the profile was not described.
	Reason string
}

// Describer generates profile descriptions through the profile describer helper task.
type Describer struct {
	profiles    *profile.Profiles
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
}

func New(profiles *profile.Profiles, tasks *auxiliary.Registry, providers *provider.Registry, transports *transport.Registry,
	credentials *credentials.Registry) *Describer {
	return &Describer{profiles: profiles, tasks: tasks, providers: providers, transports: transports, credentials: credentials}
}

// Describe generates and stores a description for the profile name with the helper settings of asker, the caller's profile settings.
// A user-written description is replaced only with overwrite; a generated one always is. Expected failures come back as an Outcome
// that is not OK, so a sweep over many profiles continues.
func (d *Describer) Describe(ctx context.Context, asker *config.Config, name string, overwrite bool) Outcome {
	canon, err := profile.Canon(name)
	if err != nil {
		return Outcome{Profile: name, Reason: strings.TrimSpace(err.Error())}
	}
	if !d.profiles.Exists(canon) {
		return Outcome{Profile: canon, Reason: "The profile does not exist."}
	}
	dir := d.profiles.Dir(canon)
	if existing := profile.ReadMeta(dir); existing.Description != "" && !existing.Generated && !overwrite {
		return Outcome{Profile: canon, Reason: "The profile already has a description written by the user. Allow overwriting to replace it."}
	}
	summary := d.profiles.Summarize(d.profiles.Config().In(canon))
	client := &auxiliary.Client{Tasks: d.tasks, Config: asker, Providers: d.providers, Transports: d.transports, Credentials: d.credentials}
	warmth := temperature
	answer, err := client.Ask(ctx, auxiliary.Request{Task: profileconfig.DescribeTask, Messages: auxiliary.Prompt(system, ask(canon, summary)),
		MaxTokens: answerTokens, Temperature: &warmth})
	if err != nil {
		return Outcome{Profile: canon, Reason: "The helper model failed: " + strings.TrimSpace(err.Error())}
	}
	described, why := parse(answer.Text)
	if why != "" {
		return Outcome{Profile: canon, Reason: why}
	}
	if err := d.profiles.SetGeneratedDescription(canon, described, overwrite); err != nil {
		var (
			notFound *profile.NotFoundError
			valErr   *profile.ValueError
		)
		if errors.As(err, &notFound) || errors.As(err, &valErr) {
			return Outcome{Profile: canon, Reason: strings.TrimSpace(err.Error())}
		}
		return Outcome{Profile: canon, Reason: "Could not save the description: " + strings.TrimSpace(err.Error())}
	}
	return Outcome{Profile: canon, OK: true, Description: described}
}

// Missing returns the profiles without a description written by the user, which a sweep describes.
func (d *Describer) Missing() ([]string, error) {
	names, err := d.profiles.List()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		if meta := profile.ReadMeta(d.profiles.Dir(name)); meta.Description == "" || meta.Generated {
			out = append(out, name)
		}
	}
	return out, nil
}

// ask formats the user prompt for one profile.
func ask(name string, summary profile.Summary) string {
	model, provided := summary.Model, summary.Provider
	if model == "" {
		model = "(not set)"
	}
	if provided == "" {
		provided = "(not set)"
	}
	var skills strings.Builder
	for _, skill := range sample(summary.Skills) {
		skills.WriteString("  - " + skill + "\n")
	}
	if skills.Len() == 0 {
		skills.WriteString("  (no skills installed)\n")
	}
	return fmt.Sprintf("Profile name: %s\nDefault model: %s\nProvider: %s\nInstalled skill count: %d\nNotable skills (up to %d):\n%s", name,
		model, provided, len(summary.Skills), mostSkills, skills.String())
}

// sample caps names to the prompt budget with evenly spaced picks, because alphabetical position says nothing about importance.
func sample(names []string) []string {
	if len(names) <= mostSkills {
		return names
	}
	out := make([]string, mostSkills)
	for i := range out {
		out[i] = names[i*len(names)/mostSkills]
	}
	return out
}

// parse extracts the description from the helper answer, returning why it could not. An answer shaped like JSON that does not parse
// was cut off and is refused; a model that never attempted JSON has its first paragraph used.
func parse(raw string) (string, string) {
	text := strings.TrimSpace(auxiliary.Unfence(raw))
	if start, end := strings.Index(text, "{"), strings.LastIndex(text, "}"); start >= 0 && end > start {
		var answer struct {
			Description *string `json:"description"`
		}
		if json.Unmarshal([]byte(text[start:end+1]), &answer) == nil {
			if answer.Description == nil || strings.TrimSpace(*answer.Description) == "" {
				return "", "The helper model answered without a description."
			}
			return clip(*answer.Description), ""
		}
	}
	if strings.HasPrefix(text, "{") {
		return "", "The helper model returned a cut-off or malformed answer, so nothing was saved."
	}
	paragraph, _, _ := strings.Cut(text, "\n\n")
	if paragraph = strings.TrimSpace(paragraph); paragraph == "" {
		return "", "The helper model returned an empty answer."
	}
	return clip(paragraph), ""
}

// clip trims text and shortens it to mostRunes characters.
func clip(text string) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= mostRunes {
		return text
	}
	return strings.TrimSpace(string([]rune(text)[:mostRunes]))
}
