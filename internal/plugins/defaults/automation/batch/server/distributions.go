package server

import (
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	batchconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/config"
)

// Distribution defines toolset sampling probabilities; each entry joins toolsets or tools with '+'.
type Distribution struct {
	Name, About string
	Chances     []Chance
	// Own is true for user-defined custom distributions.
	Own bool
}

type Chance struct {
	Entry   string
	Percent int
}

// Built-in toolset sampling distributions. Specifying web_search grants search without page fetching.
var builtin = []Distribution{
	{Name: "default", About: "All available tools, all the time",
		Chances: []Chance{{"web", 100}, {"vision", 100}, {"image_gen", 100}, {"terminal", 100}, {"file", 100}, {"browser", 100}}},
	{Name: "image_gen", About: "Heavy focus on image generation with vision and web support",
		Chances: []Chance{{"image_gen", 90}, {"vision", 90}, {"web", 55}, {"terminal", 45}}},
	{Name: "research", About: "Web research with vision analysis and reasoning",
		Chances: []Chance{{"web", 90}, {"browser", 70}, {"vision", 50}, {"terminal", 10}}},
	{Name: "science", About: "Scientific research with web, terminal, file, and browser capabilities",
		Chances: []Chance{{"web", 94}, {"terminal", 94}, {"file", 94}, {"vision", 65}, {"browser", 50}, {"image_gen", 15}}},
	{Name: "development", About: "Terminal, file tools, and reasoning with occasional web lookup",
		Chances: []Chance{{"terminal", 80}, {"file", 80}, {"web", 30}, {"vision", 10}}},
	{Name: "safe", About: "All tools except terminal for safety",
		Chances: []Chance{{"web", 80}, {"browser", 70}, {"vision", 60}, {"image_gen", 60}}},
	{Name: "balanced", About: "Equal probability of all toolsets",
		Chances: []Chance{{"web", 50}, {"vision", 50}, {"image_gen", 50}, {"terminal", 50}, {"file", 50}, {"browser", 50}}},
	{Name: "minimal", About: "Only web tools for basic research",
		Chances: []Chance{{"web", 100}}},
	{Name: "terminal_only", About: "Terminal and file tools for code execution tasks",
		Chances: []Chance{{"terminal", 100}, {"file", 100}}},
	{Name: "terminal_web", About: "Terminal and file tools with web search for documentation lookup",
		Chances: []Chance{{"terminal", 100}, {"file", 100}, {"web", 100}}},
	{Name: "creative", About: "Image generation and vision analysis focus",
		Chances: []Chance{{"image_gen", 90}, {"vision", 90}, {"web", 30}}},
	{Name: "reasoning", About: "Heavy research and reasoning with minimal other tools",
		Chances: []Chance{{"web", 90}, {"file", 60}, {"terminal", 20}}},
	{Name: "browser_use", About: "Full browser interaction with search, vision, and page control",
		Chances: []Chance{{"browser", 100}, {"web", 80}, {"vision", 70}}},
	{Name: "browser_only", About: "Only browser automation tools for pure web interaction tasks",
		Chances: []Chance{{"browser", 100}}},
	{Name: "browser_tasks", About: "Browser tasks with web search to find pages, which Google blocks",
		Chances: []Chance{{"browser+web_search", 97}, {"vision", 12}, {"terminal", 15}}},
	{Name: "terminal_tasks", About: "Terminal and file tools nearly always, occasional other tools",
		Chances: []Chance{{"terminal", 97}, {"file", 97}, {"web", 97}, {"browser", 75}, {"vision", 50}, {"image_gen", 10}}},
	{Name: "mixed_tasks", About: "Browser, terminal and file tools nearly always, for complex tasks",
		Chances: []Chance{{"browser", 92}, {"terminal", 92}, {"file", 92}, {"web", 35}, {"vision", 15}, {"image_gen", 15}}},
}

// Distributions returns built-in and custom distributions for the profile, with custom entries overriding built-ins of the same name.
func Distributions(cfg *config.Config) []Distribution {
	out := slices.Clone(builtin)
	own := cast.ToStringMap(cfg.Get(batchconfig.Distributions))
	names := make([]string, 0, len(own))
	for name := range own {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fields := cast.ToStringMap(own[name])
		chances, err := parseChances(cast.ToString(fields[batchconfig.Chances]))
		if err != nil || len(chances) == 0 {
			continue
		}
		d := Distribution{Name: name, About: cast.ToString(fields[batchconfig.About]), Chances: chances, Own: true}
		if i := slices.IndexFunc(out, func(b Distribution) bool { return b.Name == name }); i >= 0 {
			out[i] = d
			continue
		}
		out = append(out, d)
	}
	return out
}

// lookup finds a distribution by name.
func lookup(cfg *config.Config, name string) (Distribution, bool) {
	for _, d := range Distributions(cfg) {
		if d.Name == name {
			return d, true
		}
	}
	return Distribution{}, false
}

// Choices returns config options for all available distributions.
func Choices(values *config.Config) []config.Option {
	var options []config.Option
	for _, d := range Distributions(values) {
		options = append(options, config.Option{Value: d.Name, Title: d.Name, About: d.About})
	}
	return options
}

// parseChances parses toolset probability pairs such as "web:90, file:60, terminal+file:30".
func parseChances(text string) ([]Chance, error) {
	var out []Chance
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == '\n' }) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		entry, percent, ok := strings.Cut(part, ":")
		if !ok {
			entry, percent, ok = strings.Cut(part, "=")
		}
		entry, percent = strings.TrimSpace(entry), strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(percent), "%"))
		n, err := strconv.Atoi(percent)
		if !ok || entry == "" || err != nil || n < 0 || n > 100 {
			return nil, fmt.Errorf("%q is not a valid toolset percentage. Use name:percent format, such as web:90.",
				part)
		}
		out = append(out, Chance{Entry: entry, Percent: n})
	}
	return out, nil
}

// members splits a '+'-joined entry into individual tool or toolset names.
func members(entry string) []string {
	parts := strings.Split(entry, "+")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// sample rolls each entry independently and falls back to the highest-probability entry if none are selected, warning on unknown tools.
func (d Distribution) sample(rng *rand.Rand, known func(name string) bool) (selected, warnings []string) {
	for _, chance := range d.Chances {
		parts := members(chance.Entry)
		var invalid []string
		for _, member := range parts {
			if !known(member) {
				invalid = append(invalid, member)
			}
		}
		if len(invalid) > 0 {
			warnings = append(warnings, fmt.Sprintf("Unknown tool %s in distribution %s; skipping entry.",
				strings.Join(invalid, "+"), d.Name))
			continue
		}
		if rng.Float64()*100 < float64(chance.Percent) {
			selected = append(selected, parts...)
		}
	}
	if len(selected) > 0 || len(d.Chances) == 0 {
		return selected, warnings
	}
	best, top := "", -1
	for _, chance := range d.Chances {
		if chance.Percent > top {
			best, top = chance.Entry, chance.Percent
		}
	}
	parts := members(best)
	if !slices.ContainsFunc(parts, func(member string) bool { return !known(member) }) {
		selected = append(selected, parts...)
	}
	return selected, warnings
}
