//go:build !linux && !darwin && !windows

package audio

import "os/exec"

// deviceOutput reports whether speech plays through PortAudio output streams, which it does wherever PortAudio loads.
func deviceOutput() bool { return true }

// players returns the player programs to try for the file at path: ffplay, the one known to run on this system.
func players(path string) [][]string {
	return [][]string{{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path}}
}

// stopProcess stops a player program by ending it, which every system supports.
func stopProcess(cmd *exec.Cmd) error {
	return cmd.Process.Kill()
}
