//go:build windows

package uninstall

import (
	"cmp"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// finishScript is the PowerShell cleanup body appended after $log, $wait, $paths, and $prune assignments. It waits for stdin EOF
// (icebath exit) and up to one hour for $wait, retries locked paths for 30s, prunes empty directories, and writes the log.
const finishScript = `
[void][Console]::In.ReadToEnd()
if ($wait -gt 0) { Wait-Process -Id $wait -Timeout 3600 -ErrorAction SilentlyContinue }
$lines = @("Uninstall cleanup on $(Get-Date)")
foreach ($path in $paths) {
	if (-not (Test-Path -LiteralPath $path)) {
		$lines += "$path was already removed"
		continue
	}
	$removed = $false
	for ($try = 0;$try -lt 30 -and -not $removed;$try++) {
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
	if ($removed) { $lines += "Removed $path" } else { $lines += "$path could not be removed" }
}
foreach ($dir in $prune) {
	if ((Test-Path -LiteralPath $dir) -and -not (Get-ChildItem -LiteralPath $dir -Force)) {
		try {
			[System.IO.Directory]::Delete($dir, $false)
			$lines += "Removed empty folder $dir"
		} catch {
		}
	}
}
Add-Content -LiteralPath $log -Value $lines
`

// quoted returns value as a PowerShell single-quoted literal.
func quoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// array returns values as a PowerShell array of single-quoted literals.
func array(values []string) string {
	words := make([]string, len(values))
	for i, value := range values {
		words[i] = quoted(value)
	}
	return "@(" + strings.Join(words, ", ") + ")"
}

// launch starts a hidden PowerShell process in a new process group to run the cleanup script, breaking away from the current job object
// when permitted.
func launch(work finish, stdin *os.File) error {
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
	start := func(flags uint32) error {
		cmd := exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand",
			base64.StdEncoding.EncodeToString(encoded))
		cmd.Env = proc.Environ(proc.Machine())
		cmd.Stdin = stdin
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	flags := uint32(windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP)
	err = start(flags | windows.CREATE_BREAKAWAY_FROM_JOB)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		err = start(flags)
	}
	return err
}
