package extensions

import (
	"cmp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Sections of the settings of the extensions a profile installed, one for each under extensions.<name>: whether it loads, and the
// settings its manifest declares. And under it, for one granted requests that reach what the user picks, such as MCP servers, what the
// person allows it there
type sections struct {
	host *Extensions
}

func (sections) Prefixes() []string {
	return []string{extensionsconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	// Whether each is on is not read, as reading it would make these sections again
	for _, e := range s.host.installed(values, false) {
		section := config.Section{Key: extensionsconfig.Section(e.Name), Parent: extensionsconfig.Key, Title: e.Title(),
			About: e.Title() + " extension settings", Into: extensionsconfig.Key,
			Settings: []config.Setting{{Key: extensionsconfig.Of(e.Name, extensionsconfig.Enabled), Title: "On",
				About: "Whether the extension loads.", Default: false, Custom: true}}}
		if e.Manifest != nil {
			for _, spec := range e.Manifest.Settings {
				section.Settings = append(section.Settings, setting(e.Name, spec))
			}
		}
		out = append(out, section)
		if allowed := s.host.Allowances(e); len(allowed) > 0 {
			out = append(out, config.Section{Key: extensionsconfig.Of(e.Name, extensionsconfig.Allowed), Parent: section.Key, Title: "Allowed",
				About: "What you let the extension reach", Into: extensionsconfig.Key, Settings: allowed})
		}
	}
	return out
}

// Whether the extension declares settings of its own beside whether it loads
func (e *Extension) Configurable() bool {
	return e.Manifest != nil && len(e.Manifest.Settings) > 0
}

// Setting of an extension as its manifest declares it, of the kind its type says
func setting(extension string, spec SettingSpec) config.Setting {
	s := config.Setting{Key: extensionsconfig.Of(extension, spec.Key), Title: cmp.Or(spec.Title, spec.Key), About: strs.Sentence(spec.About),
		Help: spec.Help, Env: spec.Env}
	switch spec.Type {
	case "toggle", "bool", "boolean":
		var on bool
		decode(spec.Default, &on)
		s.Default = on
	case "number", "int", "integer":
		var n int
		decode(spec.Default, &n)
		s.Default = n
	case "decimal", "float":
		var n float64
		decode(spec.Default, &n)
		s.Default = n
	case "list":
		s.Split, _ = config.SplitNamed(spec.Split)
		items := []string{}
		// A default written as one text splits as the list does, as the same text written for the setting would
		if spec.Default.Kind == yaml.ScalarNode && spec.Default.Tag != "!!null" {
			listed, _ := s.Listed(spec.Default.Value)
			for _, item := range listed {
				if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
					items = append(items, strings.TrimSpace(text))
				}
			}
		} else {
			decode(spec.Default, (*words)(&items))
		}
		if items == nil {
			items = []string{}
		}
		s.Default, s.Entry = items, &config.Entry{Noun: "item"}
	case "duration":
		var seconds int
		decode(spec.Default, &seconds)
		s.Default = time.Duration(seconds) * time.Second
	default:
		var text string
		decode(spec.Default, &text)
		s.Default = text
		s.Secret = spec.Type == "secret" || spec.Type == "password"
	}
	if len(spec.Options) > 0 && s.Kind() == config.Text {
		options := make([]config.Option, 0, len(spec.Options))
		for _, option := range spec.Options {
			options = append(options, config.Option{Value: option.Value, Title: cmp.Or(option.Title, option.Value), About: option.About})
		}
		s.Options = func() []config.Option { return options }
	}
	return s
}

// A value given for a setting an extension declares, as the settings read one: a list written as one text is the items its Split splits
// the text into, and any other value is as it is given
func asDeclared(declared config.Setting, value any) any {
	if text, isText := value.(string); isText && declared.Kind() == config.List {
		if items, ok := declared.Listed(text); ok {
			return items
		}
	}
	return value
}

// Reads a default the manifest gave into the value of its kind, leaving the zero value for none or one of another kind
func decode(node yaml.Node, into any) {
	if node.Kind != 0 {
		node.Decode(into)
	}
}
