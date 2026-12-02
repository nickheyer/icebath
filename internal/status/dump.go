package status

import (
	"context"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Lines that open and close the setup summary, so a person who pastes it and whoever reads it see where it starts and ends
const (
	dumpOpens  = "--- icebath dump ---"
	dumpCloses = "--- end dump ---"
)

// Words a mark is written as in plain text, none for a plain fact
var markWords = map[Mark]string{Good: "ok", Off: "off", Warn: "warn", Bad: "failed"}

// The setup summary a person pastes when asking for help: every section of the full report of the profile as plain text, each secret only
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

// The report as plain text a person pastes: the title of each section, then its rows two spaces in a level, each with its mark as a word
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

// Values the profile of the settings keeps that are secrets wherever they turn up in text: every setting kept secret, and every variable
// of its environment whose name says it holds one and whose value reads as one
func Secrets(cfg *config.Config) []string {
	var out []string
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			if setting.Secret {
				if value := cfg.GetString(setting.Key); value != "" {
					out = append(out, value)
				}
			}
		}
	}
	for name, value := range cfg.Environ() {
		switch {
		case strings.HasSuffix(name, "_HEADERS"):
			// A variable of headers, one Name: Value a line or name=value pairs, such as ANTHROPIC_CUSTOM_HEADERS: each value a secret
			for _, line := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == ',' }) {
				if _, held, ok := strings.Cut(line, ":"); ok && len(strings.TrimSpace(held)) >= 4 {
					out = append(out, strings.TrimSpace(held))
				} else if _, held, ok := strings.Cut(line, "="); ok && len(strings.TrimSpace(held)) >= 4 {
					out = append(out, strings.TrimSpace(held))
				}
			}
		case redact.SecretName(name) && redact.SecretValue(value):
			out = append(out, value)
		}
	}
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
