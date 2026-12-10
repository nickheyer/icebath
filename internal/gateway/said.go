package gateway

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// said replaces expanded environment variable values and secret values from link's platform settings
// with their written variable references or redaction masks.
func (l *Link) said(text string) string {
	if text == "" || l.Config == nil {
		return text
	}
	base := gatewayconfig.Platform(l.Platform.Name)
	var swaps []swap
	for _, section := range l.Config.Sections() {
		if section.Key != base && !strings.HasPrefix(section.Key, base+".") {
			continue
		}
		for _, setting := range section.Settings {
			swaps = append(swaps, swapsOf(setting, l.Config.Get(setting.Key), l.Config.Written(setting.Key))...)
		}
	}
	// Replace longest values first so compound values are substituted completely.
	slices.SortStableFunc(swaps, func(a, b swap) int { return cmp.Compare(len(b.used), len(a.used)) })
	for _, s := range swaps {
		text = swapWhole(text, s.used, s.shown)
	}
	return text
}

// swap maps a resolved setting value to its safe display representation.
type swap struct{ used, shown string }

// swapsOf produces display replacements for secret or variable-referenced setting values, matching list elements pairwise.
func swapsOf(setting config.Setting, used, written any) []swap {
	if items, ok := texts(used); ok {
		shown, ok := texts(written)
		if !ok || len(shown) != len(items) {
			return nil
		}
		var out []swap
		for i := range items {
			out = append(out, swapsOf(setting, items[i], shown[i])...)
		}
		return out
	}
	text, isText := used.(string)
	if text = strings.TrimSpace(text); !isText || text == "" {
		return nil
	}
	shown := strings.TrimSpace(cast.ToString(written))
	switch {
	case setting.Secret && !config.Reference(shown):
		return []swap{{text, config.Hidden}}
	case text != shown && config.Referencing(shown):
		return []swap{{text, shown}}
	}
	return nil
}

// texts extracts slice elements from a string-list setting value, returning false if value is not a slice.
func texts(value any) ([]any, bool) {
	switch items := value.(type) {
	case []any:
		return items, true
	case []string:
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = item
		}
		return out, true
	}
	return nil, false
}

// sayErr wraps err with setting-redacted message text while preserving the original error for unwrapping.
func (l *Link) sayErr(err error) error {
	if err == nil {
		return nil
	}
	if said := l.said(err.Error()); said != err.Error() {
		return &saidError{said: said, err: err}
	}
	return err
}

// saidError wraps an error with setting-redacted message text.
type saidError struct {
	said string
	err  error
}

func (e *saidError) Error() string { return e.said }

func (e *saidError) Unwrap() error { return e.err }

// swapWhole replaces whole-token occurrences of used with shown, avoiding partial matches inside alphanumeric words.
func swapWhole(text, used, shown string) string {
	first, _ := utf8.DecodeRuneInString(used)
	last, _ := utf8.DecodeLastRuneInString(used)
	var out strings.Builder
	kept := 0
	for from := 0; from <= len(text)-len(used); {
		at := strings.Index(text[from:], used)
		if at < 0 {
			break
		}
		at += from
		end := at + len(used)
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (at == 0 || !lettered(first) || !lettered(before)) && (end == len(text) || !lettered(last) || !lettered(after)) {
			out.WriteString(text[kept:at])
			out.WriteString(shown)
			kept, from = end, end
			continue
		}
		from = at + 1
	}
	out.WriteString(text[kept:])
	return out.String()
}

// lettered reports whether r is a letter or digit.
func lettered(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
