package tools

import (
	"fmt"
	"html"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Size limits for formatted diagnostic blocks and fields.
const (
	maxPerFile    = 20
	maxTotalChars = 4000
	maxMessage    = 300
	maxCode       = 80
	maxSource     = 80
)

// severityName returns the label for an LSP severity number and whether the number lies between 1 and 4.
func severityName(severity int) (string, bool) {
	switch severity {
	case 1:
		return "ERROR", true
	case 2:
		return "WARN", true
	case 3:
		return "INFO", true
	case 4:
		return "HINT", true
	}
	return "", false
}

// sanitize normalizes a server field to one escaped line within limit.
func sanitize(s string, limit int) string {
	s = strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	s = strings.Map(func(r rune) rune {
		if r == ' ' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	s = strs.Clip(strings.TrimSpace(s), limit)
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// format formats a diagnostic as a single 1-based line.
func (d diagnostic) format() string {
	severity, ok := severityName(d.severity())
	if !ok {
		severity = "ERROR"
	}
	out := fmt.Sprintf("%s [%d:%d] %s", severity, d.Range.Start.Line+1, d.Range.Start.Character+1, sanitize(string(d.Message), maxMessage))
	if code := sanitize(string(d.Code), maxCode); code != "" {
		out += " [" + code + "]"
	}
	if source := sanitize(string(d.Source), maxSource); source != "" {
		out += " (" + source + ")"
	}
	return out
}

// block formats error-severity diagnostics for path as a <diagnostics> XML block.
func block(path string, diags []diagnostic) string {
	var errs []diagnostic
	for _, d := range diags {
		if d.severity() == 1 {
			errs = append(errs, d)
		}
	}
	if len(errs) == 0 {
		return ""
	}
	shown := errs[:min(len(errs), maxPerFile)]
	lines := make([]string, len(shown))
	for i, d := range shown {
		lines[i] = d.format()
	}
	body := strings.Join(lines, "\n")
	if len(errs) > maxPerFile {
		body += fmt.Sprintf("\n... and %d more", len(errs)-maxPerFile)
	}
	return "<diagnostics file=\"" + html.EscapeString(path) + "\">\n" + body + "\n</diagnostics>"
}

// note formats a diagnostic block with header, truncated to maxTotalChars.
func note(path string, diags []diagnostic, header string) string {
	b := block(path, diags)
	if b == "" {
		return ""
	}
	return contexts.Elide(header+b, maxTotalChars)
}

// shift maps a pre-edit line number to its post-edit line, or false if deleted.
type shift func(line int) (int, bool)

// lineShift builds a line mapping from before to after using line diffing.
func lineShift(before, after string) shift {
	pre, post := linesOf(before), linesOf(after)
	if slices.Equal(pre, post) {
		return func(line int) (int, bool) { return line, true }
	}
	opcodes := diff.New[string](nil, pre, post, false).Opcodes()
	return func(line int) (int, bool) {
		for _, op := range opcodes {
			if op.I1 <= line && line < op.I2 {
				if op.Tag == "equal" {
					return line - op.I1 + op.J1, true
				}
				return 0, false
			}
			if line < op.I1 {
				break
			}
		}
		if len(post) > 0 {
			return len(post) - 1, true
		}
		return 0, false
	}
}

// shifted adjusts baseline diagnostic line numbers using moved, dropping deleted lines.
func shifted(baseline []diagnostic, moved shift) []diagnostic {
	out := []diagnostic{}
	for _, d := range baseline {
		start, ok := moved(d.Range.Start.Line)
		if !ok {
			continue
		}
		end, ok := moved(d.Range.End.Line)
		if !ok {
			end = start
		}
		d.Range.Start.Line, d.Range.End.Line = start, end
		out = append(out, d)
	}
	return out
}
