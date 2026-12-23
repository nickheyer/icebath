package terminal

import (
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Written returns the trimmed raw config string for key, preserving ${NAME} placeholders for logs and messages.
func Written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// Said maps resolved config values back to their raw written strings (preserving ${NAME} placeholders) for messages and logs.
type Said map[string]string

// Add records mappings from used values to written values. When slice lengths match, values pair 1:1; otherwise each used value maps to the joined written values.
func (s Said) Add(used, written []string) {
	if len(written) == 0 {
		return
	}
	whole := strings.Join(written, " ")
	for i, item := range used {
		told := whole
		if len(used) == len(written) {
			told = written[i]
		}
		if item != "" && told != item {
			s[item] = told
		}
	}
}

// Items extracts the used values from items in order and records their raw written mappings.
func (s Said) Items(items []config.Item) []string {
	var used []string
	for _, item := range items {
		s.Add(item.Used, []string{item.Written})
		used = append(used, item.Used...)
	}
	return used
}

// Text returns the trimmed resolved config string for key and records its raw written mapping.
func (s Said) Text(cfg *config.Config, key string) string {
	used := strings.TrimSpace(cfg.GetString(key))
	s.Add([]string{used}, []string{Written(cfg, key)})
	return used
}

// Say returns the raw written form for text if recorded, or text unchanged.
func (s Said) Say(text string) string {
	if told, ok := s[text]; ok {
		return told
	}
	return text
}

// All applies Say to each string in texts.
func (s Said) All(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = s.Say(text)
	}
	return out
}
