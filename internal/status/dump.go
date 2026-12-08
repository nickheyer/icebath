package status

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Lines that open and close the setup summary, so a user who pastes it and whoever reads it see where it starts and ends
const (
	dumpOpens  = "--- icebath dump ---"
	dumpCloses = "--- end dump ---"
)

// Words a mark is written as in plain text, none for a plain fact
var markWords = map[Mark]string{Good: "ok", Off: "off", Warn: "warn", Bad: "failed"}

// The setup summary a user pastes when asking for help: every section of the full report of the profile as plain text, each secret only
// as set, or by its first and last four characters when keys are asked for, then the whole text with every other secret in it masked,
// those the profile keeps by their values wherever they stand
func (s *Status) Dump(ctx context.Context, cfg *config.Config, keys bool) string {
	form := Set
	if keys {
		form = Ends
	}
	report := s.Report(ctx, cfg, Full, form, "")
	return redact.Shared(dumpOpens+"\n"+report.Text()+dumpCloses+"\n", Secrets(cfg)...)
}

// The report as plain text a user pastes: the title of each section, then its rows two spaces in a level, each with its mark as a word
// and the sentences under it, then what was left out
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

// Writes the row at the depth, the rows under it one level further in
func plain(out *strings.Builder, row Row, depth int) {
	indent := strings.Repeat("  ", depth)
	line := indent + row.Label
	if row.Value != "" {
		line += ": " + row.Value
	}
	if word := markWords[row.Mark]; word != "" {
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

// Values the logs mask for the profile of the settings: those Secrets gives, but only those of its variables while Remote Config keeps its
// settings and this process has not fetched them, so masking a log never asks the plane for them, as none of them came into the process
func Logged(cfg *config.Config) []string {
	if !cfg.Local() {
		return variables(cfg.Environ())
	}
	return Secrets(cfg)
}

// Values the profile of the settings keeps that are secrets wherever they turn up in text: every text of a setting kept secret and of each
// field kept secret of an entry of a table or a record of a list, the texts inside one that holds JSON too, such as what renews a sign-in;
// the secrets among the variables of its environment. And the headers and query parameters of its providers whose names say they hold one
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
	// Headers and query parameters of the providers whose names say they hold a secret, such as Authorization, as they are read for use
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

// Hands add each text of the value a setting holds that is a secret: every text of one kept secret, and of each entry of a table or record
// of a list, those of its fields kept secret, such as the headers of a tool server
func secretsIn(setting config.Setting, value any, add func(string)) {
	switch {
	case value == nil:
	case setting.Secret:
		texts(value, add)
	case setting.Entry != nil:
		fields := setting.Entry.Fields
		for _, entry := range entriesOf(value) {
			// An entry that is one value holds the field of no name itself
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

// Entries of a table or records of a list, none for a value that is neither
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

// Value of the field of an entry by its name, a dotted name for one inside a group of the entry, each part spelled as declared or else in
// any case. nil when it holds none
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

// Hands add every text the value holds, those inside lists and tables, and those inside a text that holds JSON, as what an extension keeps
// to renew a sign-in does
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

// Values of the variables that are secrets: each value of a variable of headers, one Name: Value a line or name=value pairs, such as
// ANTHROPIC_CUSTOM_HEADERS, and the value of each variable whose name says it holds a secret and whose value reads as one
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

// Whether a value that only the name of its variable calls a secret reads as one: letters with digits, or a long run of them, never a word,
// a number or a switch such as readonly, 8080 or enabled, which would take a common word out of every log line
func opaque(value string) bool {
	value = strings.TrimSpace(value)
	letters, digits := false, false
	for _, r := range value {
		letters = letters || unicode.IsLetter(r)
		digits = digits || unicode.IsDigit(r)
	}
	return letters && (digits || utf8.RuneCountInString(value) >= 16)
}
