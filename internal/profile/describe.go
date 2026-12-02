package profile

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Skill names a description prompt lists at most
const promptSkills = 60

// What the helper model is told when it describes a profile
const DescribeSystem = `You describe the profiles of Icebath, an agent.

A person runs several profiles: separate agent identities, each with its own
skills, model and settings. Icebath reads the description of each profile to
pick the profile that best fits a task. To do that well, every profile needs a
short, concrete description of what it is good at.

You are given a profile's:
  - Name
  - Model and provider
  - Names of the skills it has installed, a strong sign of its role and domain

Answer with one JSON object with exactly one key:

  {
    "description": "<one or two sentences of plain prose, no preamble>"
  }

Rules:
  - The description is what Icebath reads to decide whether a task goes to
    this profile. Lead with the profile's strongest capability.
  - Stay concrete. Bad: "an AI agent that helps users."
                  Good: "Reads and changes Python codebases: runs tests,
                         refactors functions, opens GitHub PRs."
  - One or two sentences, at most 280 characters in all.
  - Never invent capabilities the skills do not suggest.
  - Never write "Icebath profile" or other words about the description itself.
  - No code fences, no preamble, no closing remarks. Answer with the JSON alone.
`

// Fences a model may wrap its JSON in
var fence = regexp.MustCompile("(?mi)^```(?:json)?\\s*|\\s*```$")

// How describing one profile went
type Outcome struct {
	Name        string
	OK          bool
	Reason      string
	Description string
}

// Skill names spread evenly over the prompt's budget
func sample(names []string) []string {
	if len(names) <= promptSkills {
		return names
	}
	step := float64(len(names)) / promptSkills
	out := make([]string, promptSkills)
	for i := range out {
		out[i] = names[int(float64(i)*step)]
	}
	return out
}

func unset(text string) string {
	if text == "" {
		return "(unset)"
	}
	return text
}

// Has the helper model write what a profile is good at from its skills and model, through complete, and keeps it as written by the model;
// a description a person wrote is kept unless overwrite says otherwise. What the model could not do is an outcome that is not ok
func (p *Profiles) Describe(ctx context.Context, name string, overwrite bool, complete func(ctx context.Context, system, user string) (string, error)) (Outcome, error) {
	canon, err := Normalize(name)
	if err != nil {
		return Outcome{}, err
	}
	fail := func(reason string) (Outcome, error) { return Outcome{Name: canon, Reason: reason}, nil }
	if !p.Exists(canon) {
		return fail("There is no profile named " + canon + ".")
	}
	dir := p.Dir(canon)
	if meta := ReadMeta(dir); meta.Description != "" && !meta.DescriptionAuto && !overwrite {
		return fail("The profile has a description you wrote, so the helper model left it as it is.")
	}
	summary := p.Summarize(p.config.In(canon))
	skills := slices.Clone(summary.Skills)
	slices.Sort(skills)
	var lines []string
	for _, skill := range sample(skills) {
		lines = append(lines, "  - "+skill)
	}
	listed := strings.Join(lines, "\n")
	if listed == "" {
		listed = "  (no skills installed)"
	}
	prompt := fmt.Sprintf("Profile name: %s\nDefault model: %s\nProvider: %s\nInstalled skill count: %d\nNotable skills (up to %d):\n%s\n", canon,
		unset(summary.Model), unset(summary.Provider), len(skills), promptSkills, listed)
	raw, err := complete(ctx, DescribeSystem, prompt)
	if err != nil {
		// The whole failure, not only its kind, with what looks like a secret masked, in the log as in the answer
		said := redact.File(err.Error(), true)
		log.Info().Msgf("describe: API call failed for %s (%s)", canon, said)
		return fail("The helper model could not write a description: " + strs.Sentence(said))
	}
	description := ""
	stripped := fence.ReplaceAllString(strings.TrimSpace(raw), "")
	first, last := strings.Index(stripped, "{"), strings.LastIndex(stripped, "}")
	var parsed map[string]any
	if first >= 0 && last > first && json.Unmarshal([]byte(stripped[first:last+1]), &parsed) == nil {
		value, ok := parsed["description"].(string)
		if !ok || strings.TrimSpace(value) == "" {
			return fail("The answer of the helper model held no description.")
		}
		description = strs.Head(strings.TrimSpace(value), 280)
	} else {
		if strings.HasPrefix(stripped, "{") {
			log.Info().Msgf("describe: %s aux response looked JSON-shaped but failed to parse (likely truncated), so the raw fragment is "+
				"not kept", canon)
			return fail("The answer of the helper model was cut off or broken, so nothing was kept.")
		}
		paragraph, _, _ := strings.Cut(strings.TrimSpace(raw), "\n\n")
		if paragraph == "" {
			return fail("The helper model gave an empty answer.")
		}
		description = strs.Head(paragraph, 280)
	}
	auto := true
	if err := WriteMeta(dir, MetaUpdate{Description: &description, DescriptionAuto: &auto}); err != nil {
		return fail("The description could not be saved in profile.yaml: " + strs.Sentence(err.Error()))
	}
	return Outcome{Name: canon, OK: true, Reason: "described", Description: description}, nil
}

// Profiles that can be described, those without a description a person wrote when missingOnly
func (p *Profiles) Describable(missingOnly bool) ([]string, error) {
	names, err := p.List()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		meta := ReadMeta(p.Dir(name))
		if !(missingOnly && strings.TrimSpace(meta.Description) != "" && !meta.DescriptionAuto) {
			out = append(out, name)
		}
	}
	return out, nil
}
