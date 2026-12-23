package audio

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// deviceOutput reports whether speech plays through PortAudio output streams, which it does on Linux.
func deviceOutput() bool { return true }

// players returns the player programs to try for the file at path, in order. An empty path lists them without preparing anything.
func players(path string) [][]string {
	var out [][]string
	if proc.Termux() {
		out = append(out, []string{"play-audio", path}, []string{"mpv", "--no-video", "--really-quiet", path})
	}
	if wslPowershell() {
		if path == "" {
			out = append(out, []string{"powershell.exe"})
		} else if ps := wslPlayer(path); ps != nil {
			out = append(out, ps)
		}
	}
	return append(out, []string{"pw-play", path}, []string{"paplay", path}, []string{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path},
		[]string{"aplay", "-q", path})
}

// wslPlayer builds a shell command that plays audio on Windows from WSL, through ffmpeg and PowerShell.
func wslPlayer(path string) []string {
	text := func(argv ...string) string {
		out, err := output(argv, 3*time.Second)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	}
	winTemp := text("cmd.exe", "/c", "echo %TEMP%")
	if winTemp == "" {
		return nil
	}
	linuxTemp := text("wslpath", "-u", winTemp)
	if linuxTemp == "" {
		return nil
	}
	wav := filepath.Join(linuxTemp, "icebath-tts-"+strs.Random(4)+".wav")
	winWAV := text("wslpath", "-w", wav)
	if winWAV == "" {
		return nil
	}
	script := fmt.Sprintf("(New-Object Media.SoundPlayer '%s').PlaySync()", strings.ReplaceAll(winWAV, "'", "''"))
	play := strs.Quote("ffmpeg", "-i", path, "-f", "wav", wav, "-loglevel", "quiet", "-y") + " && " +
		strs.Quote("powershell.exe", "-NoProfile", "-Command", script)
	return []string{proc.Shell(), "-c", fmt.Sprintf("( %s ); rc=$?; %s; exit $rc", play, strs.Quote("rm", "-f", wav))}
}

// stopProcess asks a player program to stop.
func stopProcess(cmd *exec.Cmd) error {
	return cmd.Process.Signal(syscall.SIGTERM)
}
