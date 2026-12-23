package status

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Header and footer lines delimiting pasted diagnostic dumps.
const (
	dumpOpens  = "--- icebath dump ---"
	dumpCloses = "--- end dump ---"
)

// Text labels for status marks in plain-text dumps (Plain has no label).
var markWords = sync.OnceValue(func() map[Mark]string { return map[Mark]string{Good: "ok", Off: "off", Warn: "warn", Bad: "failed"} })

// Dump formats a plain-text status report for the profile with all secrets redacted.
func (s *Status) Dump(ctx context.Context, cfg *config.Config, keys bool) string {
	form := Set
	if keys {
		form = Ends
	}
	report := s.Report(ctx, cfg, Full, form, "")
	var secrets []string
	if cfg != nil {
		secrets = append(Secrets(cfg), redact.GotOf(cfg.Profile())...)
	}
	return redact.Shared(dumpOpens+"\n"+report.Text()+dumpCloses+"\n", secrets...)
}

// Text renders the report as indented plain text.
func (r Report) Text() string {
	var out strings.Builder
	for i, section := range r.Sections {
		if i > 0 {
			out.WriteString("\n")
		}
		fmt.Fprintf(&out, "%s:\n", section.Title)
		for _, row := range section.Rows {
			plain(&out, row, 1)
		}
	}
	if left := r.Left(); left != "" {
		fmt.Fprintf(&out, "\n%s\n", left)
	}
	return out.String()
}

// plain writes a row and its child rows at the given indentation depth.
func plain(out *strings.Builder, row Row, depth int) {
	indent := strings.Repeat("  ", depth)
	line := indent + row.Label
	if row.Value != "" {
		line += ": " + row.Value
	}
	if word := markWords()[row.Mark]; word != "" {
		line += " [" + word + "]"
	}
	out.WriteString(line + "\n")
	for _, note := range row.Notes {
		out.WriteString(indent + "  > " + note + "\n")
	}
	for _, child := range row.Rows {
		plain(out, child, depth+1)
	}
}

// Logged returns secret values to scrub from logs without triggering remote config fetches.
func Logged(cfg *config.Config) []string {
	if !cfg.Local() {
		return variables(cfg.Environ())
	}
	return Secrets(cfg)
}

// Secrets collects all secret values configured in the profile, including nested fields, JSON strings, env vars, and provider headers.
func Secrets(cfg *config.Config) []string {
	cfg = cfg.Reading()
	var out []string
	add := func(value string) {
		out = append(out, value)
	}
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret || setting.Entry != nil {
				secretsIn(setting, cfg.Get(setting.Key), add)
			}
		}
	}
	out = append(out, variables(cfg.Environ())...)
	// Include provider headers and query parameters with secret-like names
	providers := cfg.View(providerconfig.Key)
	for _, provider := range providers.Names() {
		for _, key := range []string{providerconfig.ExtraHeaders, providerconfig.ExtraQuery} {
			table, _ := providers.View(provider).Get(key).(map[string]any)
			for name, value := range table {
				if text := strings.TrimSpace(fmt.Sprint(value)); value != nil && len(text) >= 4 &&
					redact.SecretName(strings.ReplaceAll(name, "-", "_")) {
					out = append(out, text)
				}
			}
		}
	}
	return out
}

// secretsIn traverses setting values and passes any secret strings to add.
func secretsIn(setting config.Setting, value any, add func(string)) {
	switch {
	case value == nil:
	case setting.Secret:
		texts(value, add)
	case setting.Entry != nil:
		fields := setting.Entry.Fields
		for _, entry := range entriesOf(value) {
			// Single-value entries store the unnamed field directly
			if len(fields) == 1 && fields[0].Key == "" {
				secretsIn(fields[0], entry, add)
				continue
			}
			record, _ := entry.(map[string]any)
			for _, field := range fields {
				secretsIn(field, fieldOf(record, field.Key), add)
			}
		}
	}
}

// entriesOf extracts items from a map or slice value.
func entriesOf(value any) []any {
	switch held := value.(type) {
	case map[string]any:
		return slices.Collect(maps.Values(held))
	case []any:
		return held
	case []string:
		out := make([]any, len(held))
		for i, item := range held {
			out[i] = item
		}
		return out
	}
	return nil
}

// fieldOf looks up a possibly dotted, case-insensitive field path in record.
func fieldOf(record map[string]any, name string) any {
	var value any = record
	for part := range strings.SplitSeq(name, ".") {
		held, _ := value.(map[string]any)
		next, ok := held[part]
		if !ok {
			for key, item := range held {
				if strings.EqualFold(key, part) {
					next, ok = item, true
					break
				}
			}
		}
		if !ok {
			return nil
		}
		value = next
	}
	return value
}

// texts passes all string values in value (including nested JSON strings) to add.
func texts(value any, add func(string)) {
	switch held := value.(type) {
	case string:
		add(held)
		if trimmed := strings.TrimSpace(held); strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var inner any
			if json.Unmarshal([]byte(trimmed), &inner) == nil {
				texts(inner, add)
			}
		}
	case []string:
		for _, item := range held {
			texts(item, add)
		}
	case []any:
		for _, item := range held {
			texts(item, add)
		}
	case map[string]any:
		for _, item := range held {
			texts(item, add)
		}
	}
}

// variables extracts secret values from *_HEADERS variables and secret-named environment variables.
func variables(env map[string]string) []string {
	var out []string
	for name, value := range env {
		switch {
		case strings.HasSuffix(name, "_HEADERS"):
			for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == ',' }) {
				if _, held, ok := strings.Cut(line, ":"); ok && len(strings.TrimSpace(held)) >= 4 {
					out = append(out, strings.TrimSpace(held))
				} else if _, held, ok := strings.Cut(line, "="); ok && len(strings.TrimSpace(held)) >= 4 {
					out = append(out, strings.TrimSpace(held))
				}
			}
		case redact.SecretName(name) && redact.SecretValue(value) && opaque(value):
			out = append(out, value)
		}
	}
	return out
}

// opaque reports whether a value looks like an actual secret rather than a short word, port, or boolean.
func opaque(value string) bool {
	value = strings.TrimSpace(value)
	letters, digits := false, false
	for _, r := range value {
		letters = letters || unicode.IsLetter(r)
		digits = digits || unicode.IsDigit(r)
	}
	return letters && (digits || utf8.RuneCountInString(value) >= 16)
}
