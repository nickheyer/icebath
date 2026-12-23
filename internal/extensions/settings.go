package extensions

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// sections registers dynamic config sections for installed extensions and their per-request Allowed subsections.
type sections struct {
	host *Extensions
}

func (sections) Prefixes() []string {
	return []string{extensionsconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	// Pass on=false so discovering sections does not recursively evaluate settings.
	for _, e := range s.host.installed(values, false) {
		section := config.Section{Key: extensionsconfig.Section(e.Name), Parent: extensionsconfig.Key, Title: e.Title(),
			About: e.Title() + " extension settings", Into: extensionsconfig.Key,
			Settings: []config.Setting{{Key: extensionsconfig.Of(e.Name, extensionsconfig.Enabled), Title: "On",
				About: "Whether the extension is enabled.", Default: false, Custom: true, Slash: "extensions",
				Domain: &config.Domain{
					Domain:  "extensions",
					Service: "icebath.extensions.v1.ExtensionService",
					RPCs:    []string{"List", "Watch", "Turn"},
					Label:   "Extensions",
				}}}}
		if e.Manifest != nil {
			for _, spec := range e.Manifest.Settings {
				section.Settings = append(section.Settings, setting(e.Name, spec))
			}
		}
		out = append(out, section)
		if allowed := s.host.Allowances(e); len(allowed) > 0 {
			out = append(out, config.Section{Key: extensionsconfig.Of(e.Name, extensionsconfig.Allowed), Parent: section.Key, Title: "Allowed",
				About: "Resources this extension may access", Into: extensionsconfig.Key, Settings: allowed})
		}
	}
	return out
}

// writeEnabled turns an installed extension on or off when a guarded write (Config.Change, such as a pack seeding its settings) sets
// its enabled setting, so the write refuses what Turn refuses and stops, announces and tells watchers what Turn does. It leaves every
// other key under the extensions section, and the enabled setting of an extension that is not installed, to the plain write.
func (h *Extensions) writeEnabled(cfg *config.Config, key string, value any) (bool, error) {
	name, ok := strings.CutPrefix(key, extensionsconfig.Key+".")
	if !ok {
		return false, nil
	}
	if name, ok = strings.CutSuffix(name, "."+extensionsconfig.Enabled); !ok || !ValidName(name) || !h.Has(cfg, name) {
		return false, nil
	}
	on := false
	if value != nil {
		if _, declared, found := cfg.Setting(key); found {
			checked, err := declared.Check(value)
			if err != nil {
				return true, err
			}
			value = checked
		}
		turned, isBool := value.(bool)
		if !isBool {
			return true, fmt.Errorf("%s takes on or off.", key)
		}
		on = turned
	}
	return true, h.Turn(cfg, name, on)
}

// Configurable reports whether e declares custom settings beyond its enabled toggle.
func (e *Extension) Configurable() bool {
	return e.Manifest != nil && len(e.Manifest.Settings) > 0
}

// setting converts a manifest SettingSpec into a typed config.Setting.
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
		// Split a scalar list default using the setting's configured Split delimiter.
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
		s.Secret = spec.secret()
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

// asDeclared splits string values for list settings using declared.Split, leaving other values unchanged.
func asDeclared(declared config.Setting, value any) any {
	if text, isText := value.(string); isText && declared.Kind() == config.List {
		if items, ok := declared.Listed(text); ok {
			return items
		}
	}
	return value
}

// decode unmarshals a manifest default YAML node into into if present.
func decode(node yaml.Node, into any) {
	if node.Kind != 0 {
		node.Decode(into)
	}
}
