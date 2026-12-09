package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
)

// parts lists the sections folded into the Voice area. Each section is a Voice part with a page that lists its settings.
var parts = []string{speechconfig.STT, speechconfig.TTS, speechconfig.Wake}

// section returns the settings that a page lists as options. They come from the key section only, not from the sections folded into it,
// and skip the leave keys that the page shows elsewhere. shown ends with the advanced settings while they are too few for a separate
// Advanced row, and behind contains them when OwnAdvanced gives that row.
func (p *page) section(key string, leave ...string) (shown, behind []*configv1.Setting) {
	everyday, advanced := p.options.Own(key, leave...)
	if _, _, ok := p.options.OwnAdvanced(key, leave...); ok {
		return everyday, advanced
	}
	return append(everyday, advanced...), nil
}

// advanced opens the advanced settings list for the key section on a Voice page, the way Settings opens the advanced settings for a
// section. It skips the leave keys like section does, and returns nil when the section has too few advanced settings for a separate list.
func (p *page) advanced(key string, leave ...string) tea.Cmd {
	if _, open, ok := p.options.OwnAdvanced(key, leave...); ok {
		return open()
	}
	return nil
}

// advancedRow returns the cells for the row that opens the advanced settings on a Voice page, or nil when the section has too few
// advanced settings for that row.
func (p *page) advancedRow(key string, leave ...string) []string {
	cells, _, _ := p.options.OwnAdvanced(key, leave...)
	return cells
}

// settingsOf returns the settings for keys from the last read, in the given order. It skips a key when the last read has no setting for
// that key.
func (p *page) settingsOf(keys ...string) []*configv1.Setting {
	var out []*configv1.Setting
	for _, key := range keys {
		if setting := p.options.Setting(key); setting != nil {
			out = append(out, setting)
		}
	}
	return out
}

// encode writes value as YAML and trims the white space around the text. A list or a map takes more than one line.
func encode(value any) (string, error) {
	text, err := yaml.Marshal(value)
	return strings.TrimSpace(string(text)), err
}

// decodeYAML parses text as YAML and returns the value.
func decodeYAML(text string) (any, error) {
	var value any
	err := yaml.Unmarshal([]byte(text), &value)
	return value, err
}

// asList returns the text items that are not blank in a list decoded from YAML, or nil when value is not a list.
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
