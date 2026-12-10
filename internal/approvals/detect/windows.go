package detect

import (
	"strings"

	"github.com/dlclark/regexp2/v2"
)

// Windows hardline floor rules (shutdown, format, disk wipe, and drive-root deletion) reachable directly or via powershell/pwsh/cmd.
// Windows path variants normalize backslashes to / before matching.
const (
	// Drive root prefix (C:/, C:/*, or C:/*.*).
	driveRoot = `[a-z]:/+(?:\*(?:\.\*)?)?`
	// Quoted drive root ending its shell word after optional ./, .., globs, or glued redirections.
	driveQuoted = `["'](?:` + driveRoot + `)["'](?:(?:\.\.?)?/)*(?:\.\.?)?(?:\*(?:\.\*)?)?(?=\s|$|[)` + "`" + `;|&<>])`
	// Word boundary preventing cmdlet prefixes like Stop-Computer.ps1 from matching.
	cmdletEnd = `(?![\w.\\/-])`
	// Negative lookahead matching only when a statement omits an unquoted bare -WhatIf preview flag.
	psNotWhatIf = `(?!(?=(?:[^\r\n;&|"'` + "`" + `(){}$@#]*[^\r\n;&|"'` + "`" + `(){}$@#\s,])?\s+-whatif(?:\s|["']?$))` +
		`(?![^\r\n;&|"'` + "`" + `(){}$@#]*-whatif:)(?![^\r\n;&|]*\s(?:clear-disk|(?:restart|stop)-computer)(?![\w.\\/-])))`
	// Cmdlets supporting -WhatIf preview exemptions.
	psWhatIfGuarded = `(?<![\w.\\/-])(?:clear-disk|(?:restart|stop)-computer)` + cmdletEnd
)

var (
	// Matches a guarded cmdlet lacking a valid -WhatIf in a single statement.
	whatIfUnguarded = regexp2.MustCompile(dialect(psWhatIfGuarded+psNotWhatIf), regexp2.IgnoreCase)
	// Matches any other destructive verb that invalidates a -WhatIf preview across the command.
	whatIfOtherHardline = regexp2.MustCompile(dialect(`(?<![\w.\\/$-])(?:format-volume|format(?:\.com)?|remove-item|ri|rm|rd|rmdir|del`+
		`|erase|mkfs(?:\.\w+)?|dd|kill|shutdown|reboot|halt|poweroff|init|telinit|systemctl)(?![\w-])`), regexp2.IgnoreCase)
)

// whatIfPreviewIsReal reports whether every guarded cmdlet statement includes its own -WhatIf and no other destructive verb appears.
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

// statementBreak reports whether r terminates a PowerShell statement.
func statementBreak(r rune) bool {
	switch r {
	case '\r', '\n', '\u0085', '\u2028', '\u2029', ';', '&', '|':
		return true
	}
	return false
}

// winCmdPos anchors Windows rules at cmdpos or bare CR, optionally followed by a powershell/pwsh/cmd launcher and switches (excluding -File).
func winCmdPos(cmdpos string) string {
	return `(?:\r[^\S\r]*|` + cmdpos + `)(?:(?:[^\s;&|"'` + "`" + `]*[\\/])?(?:powershell|pwsh|cmd)(?:\.exe)?` +
		`(?:[^\S\r\n]+(?:-(?!f(?:i(?:le?)?)?(?:[\s:]|$))|/)[^\s"']+(?:[^\S\r\n]+\w+(?=[^\S\r\n]+[-/"']))?)*[^\S\r\n]+["']?)?`
}

// windowsHardlineRules returns Windows hardline rules anchored at cmdpos in evaluation order.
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

// windowsStrictRules returns strict patterns without -WhatIf exemptions when a command's preview is incomplete.
func windowsStrictRules(cmdpos string) map[string]string {
	win := winCmdPos(cmdpos)
	return map[string]string{
		"system shutdown/reboot (PowerShell)": win + `(?:restart|stop)-computer` + cmdletEnd,
		"wipe disk (Clear-Disk)":              win + `clear-disk` + cmdletEnd,
	}
}
