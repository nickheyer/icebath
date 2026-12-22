package audio

import (
	"fmt"
	"os/exec"
	"strings"
)

// deviceOutput reports whether speech plays through PortAudio output streams, which it does on Windows.
func deviceOutput() bool { return true }

// players returns the player programs to try for the file at path, in order: PowerShell's sound player for WAV files, then ffplay.
func players(path string) [][]string {
	var out [][]string
	if path == "" || strings.HasSuffix(strings.ToLower(path), ".wav") {
		script := fmt.Sprintf("(New-Object Media.SoundPlayer '%s').PlaySync()", strings.ReplaceAll(path, "'", "''"))
		out = append(out, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script})
	}
	return append(out, []string{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path})
}

// stopProcess stops a player program, which Windows does by ending it.
func stopProcess(cmd *exec.Cmd) error {
	return cmd.Process.Kill()
}
