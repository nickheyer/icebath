package audio

import (
	"os/exec"
	"syscall"
)

// deviceOutput reports whether speech plays through PortAudio output streams. On a Mac opening an output stream asks for microphone
// permission, so speech plays through afplay instead.
func deviceOutput() bool { return false }

// players returns the player programs to try for the file at path, in order: afplay, which every Mac has, then ffplay.
func players(path string) [][]string {
	return [][]string{{"afplay", path}, {"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path}}
}

// stopProcess asks a player program to stop.
func stopProcess(cmd *exec.Cmd) error {
	return cmd.Process.Signal(syscall.SIGTERM)
}
