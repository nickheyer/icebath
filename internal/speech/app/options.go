package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
)

// parts lists the subsections included under the Voice area.
var parts = []string{speechconfig.STT, speechconfig.TTS, speechconfig.Live, speechconfig.Wake}

// section returns the settings for key, excluding leave keys. shown includes advanced settings when too few for a separate row.
func (p *page) section(key string, leave ...string) (shown, behind []*configv1.Setting) {
	everyday, advanced := p.options.Own(key, leave...)
	if _, _, ok := p.options.OwnAdvanced(key, leave...); ok {
		return everyday, advanced
	}
	return append(everyday, advanced...), nil
}

// advanced opens the advanced settings list for key, or returns nil if there are too few.
func (p *page) advanced(key string, leave ...string) tea.Cmd {
	if _, open, ok := p.options.OwnAdvanced(key, leave...); ok {
		return open()
	}
	return nil
}

// advancedRow returns the cells for the Advanced settings row, or nil if not needed.
func (p *page) advancedRow(key string, leave ...string) []string {
	cells, _, _ := p.options.OwnAdvanced(key, leave...)
	return cells
}

// settingsOf returns the settings for keys from the last read in order, skipping missing keys.
func (p *page) settingsOf(keys ...string) []*configv1.Setting {
	var out []*configv1.Setting
	for _, key := range keys {
		if setting := p.options.Setting(key); setting != nil {
			out = append(out, setting)
		}
	}
	return out
}

// encode marshals value as trimmed YAML.
func encode(value any) (string, error) {
	text, err := yaml.Marshal(value)
	return strings.TrimSpace(string(text)), err
}

// decodeYAML unmarshals text as YAML.
func decodeYAML(text string) (any, error) {
	var value any
	err := yaml.Unmarshal([]byte(text), &value)
	return value, err
}

// asList extracts non-empty strings from a decoded YAML list.
func asList(value any) []string {
	items, _ := value.([]any)
	var out []string
	for _, item := range items {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			out = append(out, text)
		}
	}
	return out
}
