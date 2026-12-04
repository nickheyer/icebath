package terminal

import (
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Text of the setting under the key as the settings write it, trimmed, every ${NAME} kept: what a message or a log says of its value, never
// the value of a variable it names
func Written(cfg *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(cfg.Written(key)))
}

// Texts the settings gave, each as it is read for use, by the text as the settings write it, every ${NAME} kept: what a message or a log
// that names what the settings gave says in its place, so no variable's value is ever said for a reference to it. Made as Said{}
type Said map[string]string

// Adds what one setting gave as it is read for use and as it is written: item by item where both hold as many, otherwise every item read
// for use said as all that is written. An item that reads as it is written adds nothing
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

// Texts of the items of a list as they read for use, in order, learning each as the item it came from is written: what a reader of a list
// setting hands on, with every text it reads as said as the settings write it
func (s Said) Items(items []config.Item) []string {
	var used []string
	for _, item := range items {
		s.Add(item.Used, []string{item.Written})
		used = append(used, item.Used...)
	}
	return used
}

// Text of the setting under the key as it is read for use, trimmed, adding it as the settings write it
func (s Said) Text(cfg *config.Config, key string) string {
	used := strings.TrimSpace(cfg.GetString(key))
	s.Add([]string{used}, []string{Written(cfg, key)})
	return used
}

// The text as a user is told it: as the settings write it when they gave it, otherwise as it is
func (s Said) Say(text string) string {
	if told, ok := s[text]; ok {
		return told
	}
	return text
}

// Texts as a user is told them, each as Say says it
func (s Said) All(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = s.Say(text)
	}
	return out
}
