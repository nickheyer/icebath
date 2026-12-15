package detect

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
)

// Maximum carrier recursion depth for wmic shadowcopy detection.
const maxWmicDepth = 3

// Matches shadowcopy followed by delete in wmic arguments.
var wmicDelete = regexp2.MustCompile(dialect(`\sshadowcopy\b.*\sdelete\b`), regexp2.IgnoreCase|regexp2.Singleline)

// wmicShadowDelete reports whether text invokes wmic shadowcopy delete directly or inside an embedded command up to maxWmicDepth levels
// deep, covering unwrapped command words (start, call, doas, xargs), wrapper shell strings (ssh, wsl, su -c), and execFindings payloads
// (shell -c, PowerShell -Command, encoded/carried code, cmd /c).
func wmicShadowDelete(l shell.Lexer, text string, depth int) bool {
	if !strings.Contains(pythonLowerName(text), "wmic") {
		return false
	}
	for ws := range l.CommandWords(text) {
		// Split path separators before Deobfuscate so Windows backslashes like C:\...\wmic are not dropped.
		name := ws.Word
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		name = strings.TrimSuffix(pythonLowerName(strings.Trim(l.Deobfuscate(name), `"'`)), ".exe")
		if name == "wmic" && matches(wmicDelete, " "+l.CommandAt(text, ws.End)) {
			return true
		}
		if depth >= maxWmicDepth {
			continue
		}
		for _, wrapped := range l.WrappedText(text, ws.Start) {
			if wrapped.Run.Shell && wmicShadowDelete(l, wrapped.Text, depth+1) {
				return true
			}
		}
	}
	for f := range execFindings(l, text) {
		switch {
		case !f.has || f.payload == "":
		case depth >= maxWmicDepth:
			if strings.Contains(pythonLowerName(f.payload), "wmic") {
				l.Unread("programs nested deeper than the analyzer allows")
			}
		case wmicShadowDelete(l, f.payload, depth+1):
			return true
		}
	}
	return false
}

// powershellEncoded reports whether text launches PowerShell with base64-encoded commands or arguments (shell.PowerShellEncoded),
// checking direct and wrapped command words, wrapper shell strings, and execFindings payloads up to maxWmicDepth levels deep.
func powershellEncoded(l shell.Lexer, text string, depth int) bool {
	lower := pythonLowerName(text)
	if !strings.Contains(lower, "powershell") && !strings.Contains(lower, "pwsh") {
		return false
	}
	for ws := range l.CommandWords(text) {
		name := ws.Word
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		name = strings.TrimSuffix(pythonLowerName(strings.Trim(l.Deobfuscate(name), `"'`)), ".exe")
		if _, ok := shell.PowerShellName(name); ok {
			if words, read := l.SpanWords(text, ws); read {
				if tokens := shell.Values(words); len(tokens) > 0 && shell.PowerShellEncoded(name, tokens[1:]) {
					return true
				}
			}
		}
		if depth >= maxWmicDepth {
			continue
		}
		for _, wrapped := range l.WrappedText(text, ws.Start) {
			if wrapped.Run.Shell && powershellEncoded(l, wrapped.Text, depth+1) {
				return true
			}
		}
	}
	if depth >= maxWmicDepth {
		return false
	}
	for f := range execFindings(l, text) {
		if f.has && f.payload != "" && powershellEncoded(l, f.payload, depth+1) {
			return true
		}
	}
	return false
}
