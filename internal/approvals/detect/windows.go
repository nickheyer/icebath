package detect

import (
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// The Windows rules of the hardline floor: power off, format, disk wipe and the recursive delete of a drive root, reachable bare, as from
// Git Bash, or behind a powershell, pwsh or cmd launcher. Backslashes reach them as /, flattened by the Windows path variant
const (
	// A drive root: C:/, C:/* or C:/*.*
	driveRoot = `[a-z]:/+(?:\*(?:\.\*)?)?`
	// A quoted drive root that ends its shell word past ./, .. and globs, or at a glued redirect such as >nul: "C:\"*.* is the root, and
	// "C:\"Users\me one word naming a folder below it. A bare root carries each rule's own end
	driveQuoted = `["'](?:` + driveRoot + `)["'](?:(?:\.\.?)?/)*(?:\.\.?)?(?:\*(?:\.\*)?)?(?=\s|$|[)` + "`" + `;|&<>])`
	// A cmdlet name ends its word: Stop-Computer.ps1 and Clear-Disk-Report name other commands
	cmdletEnd = `(?![\w.\\/-])`
	// Fails where the same statement holds a bare -WhatIf, which only previews. A quote, variable, splat, subexpression or comment before
	// it, or a comma right before it (srv1, -WhatIf is an element of a list), voids it, and so does any -WhatIf:<value>; a closing quote
	// may only end it, as in pwsh -c "... -WhatIf". A bare CR ends the statement too, and the guarded cmdlet named again later voids it: a
	// quoted newline of pwsh -c is masked to a blank, so -WhatIf<LF>Clear-Disk 1 reaches here as -WhatIf Clear-Disk 1
	psNotWhatIf = `(?!(?=(?:[^\r\n;&|"'` + "`" + `(){}$@#]*[^\r\n;&|"'` + "`" + `(){}$@#\s,])?\s+-whatif(?:\s|["']?$))` +
		`(?![^\r\n;&|"'` + "`" + `(){}$@#]*-whatif:)(?![^\r\n;&|]*\s(?:clear-disk|(?:restart|stop)-computer)(?![\w.\\/-])))`
	// Cmdlets whose -WhatIf previews without acting
	psWhatIfGuarded = `(?<![\w.\\/-])(?:clear-disk|(?:restart|stop)-computer)` + cmdletEnd
)

var (
	// A guarded cmdlet with no real -WhatIf of its own, read in one statement
	whatIfUnguarded = regexp2.MustCompile(dialect(psWhatIfGuarded+psNotWhatIf), regexp2.IgnoreCase)
	// Any other destructive verb, which voids the preview wherever it is: a masked quoted newline joins its statement onto the guarded
	// one, so the -WhatIf of pwsh -c "Clear-Disk 0<CR>Format-Volume C -WhatIf" would cover Clear-Disk
	whatIfOtherHardline = regexp2.MustCompile(dialect(`(?<![\w.\\/$-])(?:format-volume|format(?:\.com)?|remove-item|ri|rm|rd|rmdir|del`+
		`|erase|mkfs(?:\.\w+)?|dd|kill|shutdown|reboot|halt|poweroff|init|telinit|systemctl)(?![\w-])`), regexp2.IgnoreCase)
)

// Whether every guarded cmdlet only previews: each statement naming one has its own real -WhatIf, and no other destructive verb is
// anywhere in the command. PowerShell ends a statement at CR, LF, NEL, U+2028 and U+2029 as well as at ; & and |
func whatIfPreviewIsReal(command string) bool {
	if matches(whatIfOtherHardline, command) {
		return false
	}
	for _, statement := range strings.FieldsFunc(command, statementBreak) {
		if matches(whatIfUnguarded, statement) {
			return false
		}
	}
	return true
}

// Whether r ends a PowerShell statement
func statementBreak(r rune) bool {
	switch r {
	case '\r', '\n', '\u0085', '\u2028', '\u2029', ';', '&', '|':
		return true
	}
	return false
}

// Command position of a Windows rule: cmdpos or a bare CR, which PowerShell reads as a statement break where bash does not, then
// optionally a powershell, pwsh or cmd launcher with its switches, each with at most one bare value (-ExecutionPolicy Bypass), and an
// opening quote around the script. -File is not stepped over: its operand is a script path (pwsh -File Stop-Computer.ps1), not code
func winCmdPos(cmdpos string) string {
	return `(?:\r[^\S\r]*|` + cmdpos + `)(?:(?:[^\s;&|"'` + "`" + `]*[\\/])?(?:powershell|pwsh|cmd)(?:\.exe)?` +
		`(?:[^\S\r\n]+(?:-(?!f(?:i(?:le?)?)?(?:[\s:]|$))|/)[^\s"']+(?:[^\S\r\n]+\w+(?=[^\S\r\n]+[-/"']))?)*[^\S\r\n]+["']?)?`
}

// The Windows rules of the hardline floor anchored at cmdpos, in upstream's order. Shutdown and Clear-Disk hold their -WhatIf
// exemption; Format-Volume's -WhatIf does not work, so it has none. The drive-root deletes leave C:/build, a bare C: (the drive's
// working folder) and a delete a literal PowerShell -Include narrows to the next rules; a , starts or ends a root in a list, as a glued
// >nul ends it
func windowsHardlineRules(cmdpos string) []rule {
	win := winCmdPos(cmdpos)
	return []rule{
		{pattern: win + `(?:restart|stop)-computer` + cmdletEnd + psNotWhatIf, description: "system shutdown/reboot (PowerShell)"},
		{pattern: win + `format-volume` + cmdletEnd, description: "format filesystem (Format-Volume)"},
		{pattern: win + `format(?:\.com)?\s+[a-z]:`, description: "format drive (format.com)"},
		{pattern: win + `clear-disk` + cmdletEnd + psNotWhatIf, description: "wipe disk (Clear-Disk)"},
		{pattern: win + `(?:remove-item|ri|rm|rd|rmdir|del|erase)\b(?=[^\r\n;&|]*\s(?:/s\b|` + psRecurse + `))` + psIncludeNarrows +
			`[^\r\n;&|]*[\s,](?:` + driveQuoted + `|` + driveRoot + `(?:\s|$|[)` + "`" + `;|&"'<>,]))`, description: "recursive delete of drive root"},
		{pattern: cmdpos + `rm\s+` + psIncludeNarrows + `(?:-[^\s]*\s+)*(?:` + driveQuoted + `|` + driveRoot + `(?:\s|$|[)` + "`" + `;|&<>]))`,
			description: "recursive delete of drive root"},
	}
}

// The two rules with a -WhatIf exemption, without it, by description: what the floor reads when a command names whatif and the preview
// is not real
func windowsStrictRules(cmdpos string) map[string]string {
	win := winCmdPos(cmdpos)
	return map[string]string{
		"system shutdown/reboot (PowerShell)": win + `(?:restart|stop)-computer` + cmdletEnd,
		"wipe disk (Clear-Disk)":              win + `clear-disk` + cmdletEnd,
	}
}
