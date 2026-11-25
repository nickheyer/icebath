//go:build windows

package uninstall

import (
	"cmp"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// Windows PowerShell script that finishes an uninstall, after the values of $log, $wait, $paths and $prune: its standard input ends once
// icebath ended, then it waits for the window that asked, at most an hour, removes each path, trying a held one again each second for
// half a minute, removes each folder of $prune while it is empty, and writes what it did to the log. A link or junction goes itself, never
// what it leads to, as .NET removes one
const finishScript = `
[void][Console]::In.ReadToEnd()
if ($wait -gt 0) { Wait-Process -Id $wait -Timeout 3600 -ErrorAction SilentlyContinue }
$lines = @("What the uninstall of icebath removed once icebath ended, $(Get-Date)")
foreach ($path in $paths) {
	if (-not (Test-Path -LiteralPath $path)) { $lines += "Already gone: $path"; continue }
	$removed = $false
	for ($try = 0; $try -lt 30 -and -not $removed; $try++) {
		try {
			$item = Get-Item -LiteralPath $path -Force -ErrorAction Stop
			if ($item.PSIsContainer) {
				[System.IO.Directory]::Delete($path, $true)
			} else {
				[System.IO.File]::SetAttributes($path, [System.IO.FileAttributes]::Normal)
				[System.IO.File]::Delete($path)
			}
		} catch {
			Start-Sleep -Seconds 1
		}
		$removed = -not (Test-Path -LiteralPath $path)
	}
	if ($removed) { $lines += "Removed $path" } else { $lines += "Could not remove $path" }
}
foreach ($dir in $prune) {
	if ((Test-Path -LiteralPath $dir) -and -not (Get-ChildItem -LiteralPath $dir -Force)) {
		try {
			[System.IO.Directory]::Delete($dir, $false)
			$lines += "Removed the empty folder $dir"
		} catch {
		}
	}
}
Add-Content -LiteralPath $log -Value $lines
`

// Literal of PowerShell's single quotes
func quoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// Array literal of PowerShell's single quoted strings
func array(values []string) string {
	words := make([]string, len(values))
	for i, value := range values {
		words[i] = quoted(value)
	}
	return "@(" + strings.Join(words, ", ") + ")"
}

// Windows PowerShell running the script with the values of the work, in a process group of its own and with no window, so closing the
// console icebath ran in does not end it
func finisher(work finish) *exec.Cmd {
	shell, err := exec.LookPath("powershell.exe")
	if err != nil {
		shell = filepath.Join(cmp.Or(os.Getenv("SystemRoot"), `C:\Windows`), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	}
	script := "$log = " + quoted(work.log) + "\n$wait = " + strconv.Itoa(work.wait) + "\n$paths = " + array(work.paths) + "\n$prune = " +
		array(work.prune) + "\n" + finishScript
	var encoded []byte
	for _, unit := range utf16.Encode([]rune(script)) {
		encoded = append(encoded, byte(unit), byte(unit>>8))
	}
	cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(encoded))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
	return cmd
}
