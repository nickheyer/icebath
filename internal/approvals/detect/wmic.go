package detect

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Maximum carrier recursion depth for wmic shadowcopy detection.
const maxWmicDepth = 3

var (
	// Matches shadowcopy followed by delete in wmic arguments.
	wmicDelete = regexp2.MustCompile(dialect(`\sshadowcopy\b.*\sdelete\b`), regexp2.IgnoreCase|regexp2.Singleline)
	// Carrier switches preceding a nested script (only known value-taking flags consume an argument).
	carrierSwitches = regexp2.MustCompile(dialect(`(?:\s*+(?:/\w++(?::\S*+)?|-(?:ExecutionPolicy|ep|ex|WindowStyle|w|Version|v|WorkingDirectory|wd`+
		`|ConfigurationName|config|SettingsFile|settings|OutputFormat|of|InputFormat|inp|if|u|p|i|o|l|J|F|a)`+
		`\s++(?:"[^"\n]*+"|'[^'\n]*+'|[^\s;&|]++)|--?\w*+))*+`), regexp2.IgnoreCase)
	// Optional quoted window title before the program in start "title" prog.
	startTitle = regexp2.MustCompile(dialect(`\s*+"[^"\\\n]*+"(?=\s*+["\w\\/])`), regexp2.None)
	// SSH destination host token following ssh options.
	sshHost = regexp2.MustCompile(dialect(`^[^\s;&|]+`), regexp2.None)
	// Leading -Command or -c flag before a script payload.
	scriptSwitch = regexp2.MustCompile(dialect(`^-(?:Command|c)\b\s*`), regexp2.IgnoreCase)
	// Carriers inspected recursively by wmicShadowDelete.
	wmicCarriers = strs.Set("cmd", "pwsh", "powershell", "start", "call", "doas", "wsl", "xargs", "ssh")
)

// wmicShadowDelete reports whether text invokes wmic shadowcopy delete directly or through nested carrier scripts up to maxWmicDepth.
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
		switch {
		case name == "wmic":
			if matches(wmicDelete, " "+l.CommandAt(text, ws.End)) {
				return true
			}
		case wmicCarriers[name] && depth < maxWmicDepth:
			for _, script := range carrierScripts(name, l.CommandAt(text, ws.End)) {
				if wmicShadowDelete(l, script, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

// carrierScripts extracts candidate script payloads from a carrier's trailing arguments,
// returning both quoted and unquoted forms when a leading quote may wrap either the whole script or just the binary.
func carrierScripts(name, rest string) []string {
	rest = cutFirst(carrierSwitches, rest)
	if name == "start" {
		rest = cutFirst(carrierSwitches, cutFirst(startTitle, rest))
	}
	rest = strings.TrimLeftFunc(rest, strs.Space)
	if name == "ssh" {
		rest = strings.TrimLeftFunc(cutFirst(carrierSwitches, cutFirst(sshHost, rest)), strs.Space)
	}
	rest = cutFirst(scriptSwitch, rest)
	rest = strings.ReplaceAll(strings.TrimRightFunc(rest, strs.Space), `\"`, `"`)
	if rest == "" || rest[0] != '\'' && rest[0] != '"' {
		return []string{rest}
	}
	if len(rest) > 1 && rest[len(rest)-1] == rest[0] {
		return []string{rest, rest[1 : len(rest)-1]}
	}
	return []string{rest, rest[1:]}
}
