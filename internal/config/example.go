package config

import (
	"bytes"
	"cmp"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Example generates a commented config.yaml template for either global or profile scope,
// listing user-editable settings with their defaults, constraints, and environment overrides.
func (c *Config) Example(global bool) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("# icebath settings, all at their defaults.\n")
	b.WriteString("# To change one, copy it into config.yaml without its leading \"# \", or change it in /settings.\n\n")
	c = c.Reading()
	sections := Listed(c.Sections())
	titles := map[string]Section{}
	for _, section := range sections {
		titles[section.Key] = section
	}
	for _, section := range sections {
		if c.Global(section.Key) != global {
			continue
		}
		var shown []Setting
		for _, setting := range section.Settings {
			if !setting.Internal {
				shown = append(shown, setting)
			}
		}
		if len(shown) == 0 {
			continue
		}
		var path []string
		for at, ok := section, true; ok; at, ok = titles[at.Parent] {
			path = append([]string{at.Title}, path...)
		}
		heading := strings.Join(path, " › ")
		if section.About != "" {
			heading += ": " + strs.Sentence(section.About)
		}
		fmt.Fprintf(&b, "\n# ============================================================\n# %s\n# ============================================================\n", heading)
		for _, setting := range shown {
			b.WriteString("\n")
			for _, line := range setting.described(EffectiveClients(section, setting)) {
				b.WriteString("# ")
				b.WriteString(line)
				b.WriteString("\n")
			}
			text, err := snippet(setting.Key, setting.DefaultValue())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", setting.Key, err)
			}
			for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
				b.WriteString("# ")
				b.WriteString(line)
				b.WriteString("\n")
			}
		}
	}
	return b.Bytes(), nil
}

// described formats a setting's description, client scope, options, constraints, and environment overrides as comment lines.
func (s Setting) described(clients []string) []string {
	lines := []string{s.Title}
	if s.About != "" {
		lines[0] += ": " + strs.Sentence(s.About)
	}
	if s.Help != "" {
		lines = append(lines, s.Help)
	}
	if len(clients) > 0 {
		lines = append(lines, "Applies to: "+strings.Join(clients, ", ")+".")
	}
	if s.Options != nil && (s.Kind() == Choice || s.Kind() == List) {
		var values []string
		for _, option := range s.Options() {
			values = append(values, cmp.Or(option.Value, `""`))
		}
		lead := "One of: "
		if s.Kind() == List {
			lead = "Any of: "
		}
		if len(values) > 0 {
			lines = append(lines, lead+strings.Join(values, ", ")+".")
		}
	}
	if s.Kind() == Duration {
		lines = append(lines, "In "+s.UnitName()+", or a length in s, m or h.")
	}
	if takes := s.Takes(); takes != "" && (s.Kind() != Duration || s.Min != nil || s.Max != nil || s.Unlimited) {
		lines = append(lines, strs.Capital(takes)+".")
	}
	if len(s.Env) > 0 {
		lines = append(lines, "The "+strs.Or(s.Env)+" environment variable overrides it.")
		if _, records := s.Default.([]any); s.Kind() == List && !records {
			lines = append(lines, "When set as a single string (for example in an environment variable), provide a JSON array or a string where "+s.Split.said()+".")
		}
	}
	return lines
}

// snippet marshals a single key-value pair as nested YAML.
func snippet(key string, value any) (string, error) {
	parts := strings.Split(key, ".")
	doc := value
	for i := len(parts) - 1; i >= 0; i-- {
		doc = map[string]any{parts[i]: doc}
	}
	out, err := yaml.Marshal(doc)
	return string(out), err
}
