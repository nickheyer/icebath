package gateway

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// said replaces expanded environment variable values and secret values from link's platform settings
// with their written variable references or redaction masks.
func (l *Link) said(text string) string {
	if text == "" || l.Config == nil {
		return text
	}
	for _, s := range l.swaps() {
		text = swapWhole(text, s.used, s.shown)
	}
	return text
}

// swaps returns display replacements for the link's platform settings, sorted longest-first so
// compound values substitute completely. Because every log string on this link passes through them,
// they are computed once per config revision via a single bulk read.
func (l *Link) swaps() []swap {
	profile, changes := l.Config.Profile(), l.Config.Changes()
	if kept := l.swapped.Load(); kept != nil && kept.config == l.Config && kept.profile == profile && kept.changes == changes {
		return kept.swaps
	}
	reading := l.Config.Reading()
	base := gatewayconfig.Platform(l.Platform.Name)
	var swaps []swap
	for _, section := range reading.Sections() {
		if section.Key != base && !strings.HasPrefix(section.Key, base+".") {
			continue
		}
		for _, setting := range section.Settings {
			swaps = append(swaps, swapsOf(setting, reading.Get(setting.Key), reading.Written(setting.Key))...)
		}
	}
	slices.SortStableFunc(swaps, func(a, b swap) int { return cmp.Compare(len(b.used), len(a.used)) })
	// The count read before the settings were read is the one kept: a change that lands meanwhile makes the next call read again.
	l.swapped.Store(&swapsKept{config: l.Config, profile: profile, changes: changes, swaps: swaps})
	return swaps
}

// swap maps a resolved setting value to its safe display representation.
type swap struct{ used, shown string }

// swapsKept caches the computed display replacements for a single profile and Config change counter.
type swapsKept struct {
	config  *config.Config
	profile string
	changes int64
	swaps   []swap
}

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
