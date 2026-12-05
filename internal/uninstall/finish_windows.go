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

// finishScript is the cleanup's Windows PowerShell script, which runs after the lines that set $log, $wait, $paths and $prune. It reads
// standard input until icebath exits, then waits at most an hour for the window that asked. It removes each path, trying a locked one again
// each second for half a minute, removes each folder in $prune while it is empty, and writes what it did to the log. .NET removes a link
// or junction itself, never what it points to.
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

// quoted returns the value as a PowerShell single-quoted literal.
func quoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// array returns the values as a PowerShell array of single-quoted literals.
func array(values []string) string {
	words := make([]string, len(values))
	for i, value := range values {
		words[i] = quoted(value)
	}
	return "@(" + strings.Join(words, ", ") + ")"
}

// launch starts Windows PowerShell running the cleanup script, with no window and in its own process group, so closing the console icebath
// ran in does not end it. It first asks to leave the job object icebath runs in, because a job that ends its processes when it closes
// would end the cleanup with icebath. A job that does not allow leaving refuses that, and then the cleanup starts inside it.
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
