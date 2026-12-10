//go:build windows

package tty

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
)

// guardHandlesEnv names the environment variable passing inherited handle values to the guard.
const guardHandlesEnv = "ICEBATH_TTY_GUARD_HANDLES"

// powershellGuard is the PowerShell terminal guard script (handles: 0=ctrl, 1=ack, 2=capture, 3=real stderr, 4=in, 5=out).
// It buffers stderr until clean exit ('d') or restores console modes and undo sequences if the process exits unexpectedly.
const powershellGuard = `$ErrorActionPreference = 'Stop'
$handles = ([string]$env:` + guardHandlesEnv + `).Split(',')
if ($handles.Count -ne 6) { exit 2 }
function Handle([int]$index) { [IntPtr][Int64]$handles[$index] }
function Open([int]$index, [IO.FileAccess]$access) {
	$handle = New-Object Microsoft.Win32.SafeHandles.SafeFileHandle -ArgumentList (Handle $index), $true
	New-Object IO.FileStream -ArgumentList $handle, $access
}
$control = New-Object IO.StreamReader -ArgumentList (Open 0 Read), ([Text.Encoding]::ASCII)
$answer = Open 1 Write
$capture = Open 2 Read
$real = Open 3 Write
$lock = New-Object Object
$state = [hashtable]::Synchronized(@{ Held = (New-Object IO.MemoryStream); Live = $false; Seen = $false; Pumped = $false; Failed = $false })
$pump = [PowerShell]::Create()
[void]$pump.AddScript({
	param($capture, $real, $state, $lock, $token)
	$latin = [Text.Encoding]::GetEncoding(28591)
	$chunk = New-Object byte[] 32768
	while ($true) {
		$n = 0
		try { $n = $capture.Read($chunk, 0, $chunk.Length) } catch {}
		if ($n -le 0) { break }
		[Threading.Monitor]::Enter($lock)
		try {
			if ($state.Live) {
				try { $real.Write($chunk, 0, $n); $real.Flush() } catch { $state.Failed = $true }
			} else {
				$state.Held.Write($chunk, 0, $n)
				$bytes = $state.Held.ToArray()
				$at = $latin.GetString($bytes).IndexOf($token, [StringComparison]::Ordinal)
				if ($at -ge 0) {
					$state.Held.SetLength(0)
					$state.Held.Write($bytes, 0, $at)
					$state.Held.Write($bytes, $at + $token.Length, $bytes.Length - $at - $token.Length)
					$state.Seen = $true
				}
			}
		} finally { [Threading.Monitor]::Exit($lock) }
	}
	$state.Seen = $true
	$state.Pumped = $true
}).AddArgument($capture).AddArgument($real).AddArgument($state).AddArgument($lock).AddArgument($env:` + guardMarkerEnv + ` + 'e' + [char]10)
$pumping = $pump.BeginInvoke()
$clean = $false
$quiet = $false
$modes = $null
$undo = ''
while ($null -ne ($line = $control.ReadLine())) {
	if ($line -eq 'd') { $clean = $true; break }
	if ($line -eq 'q') { $quiet = $true; break }
	if ($line.StartsWith('m')) { $modes = $line.Substring(1).Split(' ') } elseif ($line.StartsWith('u')) { $undo = $line.Substring(1) }
}
if ($quiet) { exit 0 }
$fails = New-Object Collections.Generic.List[string]
function Release {
	[Threading.Monitor]::Enter($lock)
	try {
		try { $state.Held.WriteTo($real); $real.Flush() } catch { $state.Failed = $true }
		$state.Held.SetLength(0)
		$state.Live = $true
	} finally { [Threading.Monitor]::Exit($lock) }
}
if ($clean) {
	$until = [DateTime]::UtcNow.AddSeconds(2)
	while (-not $state.Seen -and [DateTime]::UtcNow -lt $until) { Start-Sleep -Milliseconds 10 }
	Release
	try { $answer.WriteByte(1); $answer.Flush() } catch { $fails.Add('acknowledging exit: ' + $_.Exception.Message) }
} else {
	try {
		$bytes = New-Object Collections.Generic.List[byte]
		for ($i = 0; $i -lt $undo.Length; $i++) {
			if ($undo[$i] -eq [char]92 -and $i + 4 -lt $undo.Length) {
				$bytes.Add([Convert]::ToByte($undo.Substring($i + 2, 3), 8))
				$i += 4
			} else {
				$bytes.Add([byte]$undo[$i])
			}
		}
		$out = Open 5 Write
		$out.Write($bytes.ToArray(), 0, $bytes.Count)
		$out.Flush()
	} catch { $fails.Add('writing terminal undo: ' + $_.Exception.Message) }
	if ($null -ne $modes) {
		try {
			$signature = '[DllImport("kernel32.dll")] public static extern bool SetConsoleMode(System.IntPtr handle, uint mode);'
			$console = Add-Type -Name Modes -Namespace TtyGuard -PassThru -MemberDefinition $signature
			if (-not $console::SetConsoleMode((Handle 4), [uint32]$modes[0])) { throw 'SetConsoleMode failed for input' }
			if (-not $console::SetConsoleMode((Handle 5), [uint32]$modes[1])) { throw 'SetConsoleMode failed for output' }
		} catch { $fails.Add('restoring terminal modes: ' + $_.Exception.Message) }
	}
	$until = [DateTime]::UtcNow.AddMilliseconds(300)
	while (-not $state.Pumped -and [DateTime]::UtcNow -lt $until) { Start-Sleep -Milliseconds 10 }
	Release
}
[void]$pump.EndInvoke($pumping)
if ($state.Failed) { $fails.Add('showing captured stderr: stderr write failed') }
if ($fails.Count -eq 0) { exit 0 }
$msg = [Text.Encoding]::UTF8.GetBytes('icebath: terminal guard: ' + ($fails -join [string][char]10) + [char]10)
try { $real.Write($msg, 0, $msg.Length); $real.Flush() } catch {}
exit 1
`

// guardCommand builds the PowerShell command using -EncodedCommand to bypass execution policy.
func guardCommand() *exec.Cmd {
	shell, err := exec.LookPath("powershell.exe")
	if err != nil {
		shell = filepath.Join(cmp.Or(os.Getenv("SystemRoot"), `C:\Windows`), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	}
	var script []byte
	for _, unit := range utf16.Encode([]rune(powershellGuard)) {
		script = append(script, byte(unit), byte(unit>>8))
	}
	return exec.Command(shell, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-EncodedCommand",
		base64.StdEncoding.EncodeToString(script))
}

// dupStderr duplicates the current stderr handle as inheritable.
func dupStderr() (*os.File, error) {
	h, err := windows.GetStdHandle(windows.STD_ERROR_HANDLE)
	if err != nil {
		return nil, err
	}
	var dup windows.Handle
	self := windows.CurrentProcess()
	if err := windows.DuplicateHandle(self, h, self, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(dup), "stderr"), nil
}

// redirectStderr redirects stderr and os.Stderr to the capture pipe.
func redirectStderr(w *os.File) error {
	if err := windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(w.Fd())); err != nil {
		return errors.Join(err, w.Close())
	}
	os.Stderr = w
	return nil
}

// restoreStderr restores stderr and os.Stderr to the original handle.
func restoreStderr(real *os.File) error {
	err := windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(real.Fd()))
	if old := os.Stderr; old != real {
		os.Stderr = real
		err = errors.Join(err, old.Close())
	}
	return err
}

// spawnGuard launches the guard in a new process group with the required inherited handles.
func spawnGuard(cmd *exec.Cmd, files []*os.File) error {
	var hs []string
	var inherit []syscall.Handle
	for _, f := range files {
		h := windows.Handle(f.Fd())
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
		inherit = append(inherit, syscall.Handle(h))
		hs = append(hs, strconv.FormatUint(uint64(h), 10))
	}
	cmd.Env = append(cmd.Env, guardHandlesEnv+"="+strings.Join(hs, ","))
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: inherit, CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	return cmd.Start()
}

// saveOrig stores the initial console input and output mode masks in t.orig.
func (t *ttyState) saveOrig() error {
	var in, out uint32
	if err := windows.GetConsoleMode(windows.Handle(t.in.Fd()), &in); err != nil {
		return err
	}
	if err := windows.GetConsoleMode(windows.Handle(t.out.Fd()), &out); err != nil {
		return err
	}
	t.orig = strconv.FormatUint(uint64(in), 10) + " " + strconv.FormatUint(uint64(out), 10)
	return nil
}
