package server

import (
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A toolset distribution: the chance in percent each entry is given to a row, an entry being toolsets or tools given together, joined by +
type Distribution struct {
	Name, About string
	Chances     []Chance
	// One of the person's own rather than built in
	Own bool
}

type Chance struct {
	Entry   string
	Percent int
}

// Distribution of the chances given in turn, an entry then its percent
func distribution(name, about string, pairs ...any) Distribution {
	d := Distribution{Name: name, About: about}
	for i := 0; i+1 < len(pairs); i += 2 {
		d.Chances = append(d.Chances, Chance{Entry: pairs[i].(string), Percent: pairs[i+1].(int)})
	}
	return d
}

// The distributions data generation samples toolsets from, in the order they are listed. A row given web_search has that tool alone of the
// web tools, as search only, with no page read
var builtin = []Distribution{
	distribution("default", "All available tools, all the time", "web", 100, "vision", 100, "image_gen", 100, "terminal", 100, "file", 100,
		"browser", 100),
	distribution("image_gen", "Heavy focus on image generation with vision and web support", "image_gen", 90, "vision", 90, "web", 55,
		"terminal", 45),
	distribution("research", "Web research with vision analysis and reasoning", "web", 90, "browser", 70, "vision", 50, "terminal", 10),
	distribution("science", "Scientific research with web, terminal, file, and browser capabilities", "web", 94, "terminal", 94, "file", 94,
		"vision", 65, "browser", 50, "image_gen", 15),
	distribution("development", "Terminal, file tools, and reasoning with occasional web lookup", "terminal", 80, "file", 80, "web", 30,
		"vision", 10),
	distribution("safe", "All tools except terminal for safety", "web", 80, "browser", 70, "vision", 60, "image_gen", 60),
	distribution("balanced", "Equal probability of all toolsets", "web", 50, "vision", 50, "image_gen", 50, "terminal", 50, "file", 50,
		"browser", 50),
	distribution("minimal", "Only web tools for basic research", "web", 100),
	distribution("terminal_only", "Terminal and file tools for code execution tasks", "terminal", 100, "file", 100),
	distribution("terminal_web", "Terminal and file tools with web search for documentation lookup", "terminal", 100, "file", 100, "web", 100),
	distribution("creative", "Image generation and vision analysis focus", "image_gen", 90, "vision", 90, "web", 30),
	distribution("reasoning", "Heavy research and reasoning with minimal other tools", "web", 90, "file", 60, "terminal", 20),
	distribution("browser_use", "Full browser interaction with search, vision, and page control", "browser", 100, "web", 80,
		"vision", 70),
	distribution("browser_only", "Only browser automation tools for pure web interaction tasks", "browser", 100),
	distribution("browser_tasks", "Browser tasks with web search to find pages, which Google blocks",
		"browser+web_search", 97, "vision", 12, "terminal", 15),
	distribution("terminal_tasks", "Terminal and file tools nearly always, occasional other tools", "terminal", 97,
		"file", 97, "web", 97, "browser", 75, "vision", 50, "image_gen", 10),
	distribution("mixed_tasks", "Browser, terminal and file tools nearly always, for complex tasks", "browser", 92, "terminal", 92,
		"file", 92, "web", 35, "vision", 15, "image_gen", 15),
}

// Distributions of the profile: the built in ones in their order, then the person's own by name, one of a built in name in its place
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

// Distribution of the profile of the name, false when it has none
func lookup(cfg *config.Config, name string) (Distribution, bool) {
	for _, d := range Distributions(cfg) {
		if d.Name == name {
			return d, true
		}
	}
	return Distribution{}, false
}

// Names of every distribution of the profile, which the Distribution setting offers
func Choices(values *config.Config) []config.Option {
	var options []config.Option
	for _, d := range Distributions(values) {
		options = append(options, config.Option{Value: d.Name, Title: d.Name, About: strs.Clip(d.About, 70)})
	}
	return options
}

// Chances written as entries with their percent, such as web:90, file:60, terminal+file:30; an error a person reads for one that does not
// read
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
			return nil, fmt.Errorf("“%s” is no toolset with a chance. Write each as a toolset or a tool, a colon and a percent, such as web:90.",
				part)
		}
		out = append(out, Chance{Entry: entry, Percent: n})
	}
	return out, nil
}

// Toolsets or tools an entry gives together
func members(entry string) []string {
	parts := strings.Split(entry, "+")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// Members a row is given: each entry rolled on its own against its chance, the members of an entry given together, and when none came up
// the likeliest entry; an entry that names what is no toolset, composite or tool, as known tells, is skipped with a warning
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
			warnings = append(warnings, fmt.Sprintf("No tool here is or belongs to %s of the distribution %s, so that entry is never given.",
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
