package detect

import (
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Deepest carrier script the wmic matcher walks into, which keeps its scan linear
const maxWmicDepth = 3

var (
	// shadowcopy and then delete among the words after wmic
	wmicDelete = regexp2.MustCompile(dialect(`\sshadowcopy\b.*\sdelete\b`), regexp2.IgnoreCase|regexp2.Singleline)
	// Switches a carrier takes before its script: cmd /s /q /c, start /b, pwsh -NoProfile -ExecutionPolicy Bypass, doas -u x, ssh -i k -p 22.
	// Only the options known to take a value take one, so powershell -NoProfile wmic ... keeps wmic as the script
	carrierSwitches = regexp2.MustCompile(dialect(`(?:\s*+(?:/\w++(?::\S*+)?|-(?:ExecutionPolicy|ep|ex|WindowStyle|w|Version|v|WorkingDirectory|wd`+
		`|ConfigurationName|config|SettingsFile|settings|OutputFormat|of|InputFormat|inp|if|u|p|i|o|l|J|F|a)`+
		`\s++(?:"[^"\n]*+"|'[^'\n]*+'|[^\s;&|]++)|--?\w*+))*+`), regexp2.IgnoreCase)
	// The quoted window title start takes before the program: start "title" prog
	startTitle = regexp2.MustCompile(dialect(`\s*+"[^"\\\n]*+"(?=\s*+["\w\\/])`), regexp2.None)
	// The host word ssh takes after its options
	sshHost = regexp2.MustCompile(dialect(`^[^\s;&|]+`), regexp2.None)
	// The -Command or -c a script may open with
	scriptSwitch = regexp2.MustCompile(dialect(`^-(?:Command|c)\b\s*`), regexp2.IgnoreCase)
	// Commands that run the script they are given, which the wmic matcher reads too
	wmicCarriers = strs.Set("cmd", "pwsh", "powershell", "start", "call", "doas", "wsl", "xargs", "ssh")
)

// Whether the text runs wmic deleting volume shadow copies: a command word that is wmic (bare, a full path, behind sudo, env or nohup)
// whose own command holds shadowcopy and then delete, in the text or in the script of a carrier (cmd /c, pwsh, powershell, start, call,
// doas, wsl, xargs, ssh host), walked the same way. depth counts the carriers already entered, past maxWmicDepth none is entered
func wmicShadowDelete(l shell.Lexer, text string, depth int) bool {
	if !strings.Contains(strings.ToLower(text), "wmic") {
		return false
	}
	for ws := range l.CommandWords(text) {
		// The path is split before the word is read as the shell reads it, which drops the backslashes of C:\...\wmic
		name := ws.Word
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
		name = strings.TrimSuffix(strings.ToLower(strings.Trim(l.Deobfuscate(name), `"'`)), ".exe")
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

// Readings of the script a carrier runs, from the words after its name: switches, a start title, the ssh host and a leading -Command
// taken off. A script that opens with a quote is read twice, as the quote may open the whole script ("wmic shadowcopy delete") or only its
// program word ("wmic" shadowcopy delete), and a normalized text that dropped its \" pairs may lack the closing quote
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
