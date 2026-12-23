package audio

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/speech/portaudio"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Environment says whether this computer can record and play sound, what blocks it, and what is worth knowing about its setup.
type Environment struct {
	// Available is true when no problem blocks recording
	Available bool
	// Problems lists what blocks recording, the most important first
	Problems []Problem
	// Notices are facts about the setup that need no fix, such as a sound server reached over SSH
	Notices []string
	// PortAudio is true when the PortAudio library loads, checked without starting the sound system
	PortAudio bool
	// Input and Output are true when a microphone and a speaker are present
	Input, Output bool
	// Termux, WSL, SSH and Container say where this process runs
	Termux, WSL, SSH, Container bool
	// Forwarded is true when a PulseAudio or PipeWire sound server is reachable
	Forwarded bool
	// Players lists the programs found that play audio files
	Players []string
}

// Commands that tell whether the Termux:API Android app is installed.
var termuxProbes = [][]string{{"pm", "list", "packages", "com.termux.api"}, {"cmd", "package", "list", "packages", "com.termux.api"}}

// termuxRecords is the notice given when PortAudio cannot load on Termux but recording works through Termux:API.
const termuxRecords = "Recording works through Termux:API, so PortAudio is not needed."

// termuxAppProblem is the problem when termux-microphone-record exists without the Termux:API app.
var termuxAppProblem = Problem{Cause: "the Termux:API Android app is not installed", Fix: "Install or update the Termux:API app."}

// found looks name up on PATH.
func found(name string) (string, bool) {
	path, err := exec.LookPath(name)
	return path, err == nil
}

// Env returns the names of the sound and desktop environment variables a helper program needs to reach the sound system.
func Env() []string {
	names := []string{"XDG_RUNTIME_DIR", "PULSE_SERVER", "PULSE_RUNTIME_PATH", "PULSE_COOKIE", "PIPEWIRE_REMOTE", "PIPEWIRE_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "WSL_DISTRO_NAME", "WSL_INTEROP", "WSLENV", "TERMUX_VERSION",
		"ANDROID_ROOT", "ANDROID_DATA", "SystemRoot", "TEMP", "TMP"}
	// Termux API scripts rely on termux-exec through LD_PRELOAD.
	if proc.Termux() {
		names = append(names, "LD_PRELOAD")
	}
	return names
}

// output runs a short helper program with the sound environment and returns what it printed.
func output(argv []string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := proc.Helper(ctx, Env(), argv...)
	cmd.Stdin = nil
	return cmd.Output()
}

// termuxMic returns the path of termux-microphone-record on Termux, or "".
func termuxMic() string {
	if !proc.Termux() {
		return ""
	}
	path, _ := found("termux-microphone-record")
	return path
}

// termuxApp reports whether the Termux:API Android app is installed, trusting the recorder on PATH when the package manager cannot tell.
func termuxApp() bool {
	if !proc.Termux() {
		return false
	}
	inconclusive := false
	for _, argv := range termuxProbes {
		out, err := output(argv, 5*time.Second)
		if err != nil {
			inconclusive = true
			continue
		}
		if strings.Contains(strings.ToLower(string(out)), "package:com.termux.api") {
			return true
		}
	}
	if _, ok := found("termux-microphone-record"); inconclusive && ok {
		log.Debug().Msg("Termux package-manager probes inconclusive, trusting termux-microphone-record binary on PATH.")
		return true
	}
	return false
}

// TermuxCapture reports whether this computer records through Termux:API: the recorder and the Android app are both present.
func TermuxCapture() bool {
	return termuxMic() != "" && termuxApp()
}

// CaptureProblem describes why this build cannot load PortAudio, given the error it failed with.
func CaptureProblem(err error) Problem {
	if proc.Termux() {
		return Problem{Cause: "this build of icebath cannot load PortAudio on Termux", Fix: "Record through Termux:API: run pkg install termux-api, " +
			"then install the Termux:API app for Android."}
	}
	return Problem{Cause: "this build of icebath cannot load PortAudio", Fix: "Use a build of icebath made for this " +
		"computer. Error: " + strings.TrimSuffix(err.Error(), ".") + "."}
}

// PortAudioProblem is the problem of a missing PortAudio library, with the way to install it on this computer.
func PortAudioProblem() Problem {
	fix := portaudioFix()
	if proc.Termux() {
		fix = "Install it with pkg install portaudio."
	}
	return Problem{Cause: "PortAudio is not installed", Fix: fix}
}

// Loads reports whether PortAudio starts cleanly.
func Loads() bool {
	_, err := portaudio.Open()
	return err == nil
}

// CaptureMissing returns why PortAudio cannot start, or nil when it starts.
func CaptureMissing() *Problem {
	_, err := portaudio.Open()
	var p Problem
	switch {
	case err == nil:
		return nil
	case Unloadable(err):
		p = CaptureProblem(err)
	case MissingLibrary(err):
		p = PortAudioProblem()
	default:
		p = Problem{Cause: "the sound system failed to start", Fix: "Error: " + strings.TrimSuffix(err.Error(), ".") + "."}
	}
	return &p
}

// InputReady reports whether at least one microphone is present.
func InputReady() bool {
	return present(portaudio.Input)
}

// OutputReady reports whether at least one speaker is present.
func OutputReady() bool {
	return present(portaudio.Output)
}

// present reports whether PortAudio lists a device for dir, or resolves a default one.
func present(dir portaudio.Direction) bool {
	pa, err := portaudio.Open()
	if err != nil {
		return false
	}
	if devices, err := pa.Devices(); err == nil {
		for _, d := range devices {
			if dir == portaudio.Input && d.MaxInputChannels > 0 || dir == portaudio.Output && d.MaxOutputChannels > 0 {
				return true
			}
		}
	}
	_, err = pa.Device(nil, dir)
	return err == nil
}

// ssh reports whether this process runs in an SSH session.
func ssh() bool {
	return os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != ""
}

// probeLibraries checks that PortAudio works and lists devices, and records a blocking problem or a notice that another path works.
func probeLibraries(env *Environment, forwarded bool, recorder string, app bool) {
	capture := recorder != "" && app
	outcome := func(termuxNotice string, problem Problem, forwardedNotice string, importFailed bool) {
		switch {
		case forwardedNotice != "" && forwarded:
			env.Notices = append(env.Notices, forwardedNotice)
		case capture:
			env.Notices = append(env.Notices, termuxNotice)
		case importFailed && recorder != "" && !app:
			env.Problems = append(env.Problems, termuxAppProblem)
		default:
			env.Problems = append(env.Problems, problem)
		}
	}
	pa, err := portaudio.Open()
	if err != nil {
		switch {
		case Unloadable(err):
			outcome(termuxRecords, CaptureProblem(err), "", true)
		case MissingLibrary(err):
			outcome(termuxRecords, PortAudioProblem(), "", true)
		default:
			outcome("PortAudio failed to start, but recording works through Termux:API.", Problem{Cause: "the sound system failed to start",
				Fix: "Error: " + strings.TrimSuffix(err.Error(), ".") + "."}, "", true)
		}
		return
	}
	devices, err := pa.Devices()
	if err != nil {
		outcome("PortAudio could not list the sound devices, but recording works through Termux:API.",
			Problem{Cause: "the sound system cannot list sound devices", Fix: "Error: " + strings.TrimSuffix(err.Error(), ".") + "."},
			"PortAudio could not list sound devices, but host audio forwarding is active so voice input works.", false)
		return
	}
	if len(devices) == 0 {
		outcome("PortAudio did not find any sound devices, but recording works through Termux:API.",
			Problem{Cause: "no microphone or speaker was found", Fix: "Connect a microphone."},
			"PortAudio found no sound devices, but host audio forwarding is active so voice input works.", false)
	}
}

// Detect checks whether this computer can record and play sound.
func Detect() Environment {
	env := Environment{Termux: proc.Termux(), WSL: wsl(), SSH: ssh(), Container: proc.Contained(), PortAudio: portaudio.Load() == nil}
	recorder, app := termuxMic(), termuxApp()
	env.Forwarded = os.Getenv("PULSE_SERVER") != "" || os.Getenv("PIPEWIRE_REMOTE") != "" || soundServer()
	report := func(notice string, problem Problem) {
		if env.Forwarded {
			env.Notices = append(env.Notices, notice)
		} else {
			env.Problems = append(env.Problems, problem)
		}
	}
	if env.SSH {
		report("icebath is running over SSH and can reach a PulseAudio or PipeWire sound server.",
			Problem{Cause: "icebath is running over SSH without access to a sound server", Fix: "Point PULSE_SERVER at your local sound server.",
				Detail: "export XDG_RUNTIME_DIR=/run/user/$(id -u)\nexport PULSE_SERVER=unix:$XDG_RUNTIME_DIR/pulse/native"})
	}
	if env.Container {
		report("icebath is running in a container with host sound forwarding active.",
			Problem{Cause: "icebath is running in a container without sound devices", Fix: "Forward the host sound server socket into the container.",
				Detail: "PulseAudio: -v $XDG_RUNTIME_DIR/pulse/native:$XDG_RUNTIME_DIR/pulse/native -e PULSE_SERVER=unix:$XDG_RUNTIME_DIR/pulse/native\n" +
					"PipeWire: -e PIPEWIRE_REMOTE=$XDG_RUNTIME_DIR/pipewire-0"})
	}
	if env.WSL {
		switch {
		case env.Forwarded:
			env.Notices = append(env.Notices, "icebath is running in WSL and can reach a PulseAudio or PipeWire sound server.")
		case wslPowershell():
			env.Notices = append(env.Notices, "icebath is running in WSL without a PulseAudio bridge, so speech plays through PowerShell.")
			env.Problems = append(env.Problems, Problem{Cause: "icebath is running in WSL without a PulseAudio bridge for recording",
				Fix: "Set PULSE_SERVER=unix:/mnt/wslg/PulseServer.", Detail: "Make ~/.asoundrc point ALSA at PulseAudio\n" +
					"Check it with arecord -d 3 test.wav && aplay test.wav"})
		default:
			env.Problems = append(env.Problems, Problem{Cause: "icebath is running in WSL and cannot reach the Windows sound server",
				Fix: "Set PULSE_SERVER=unix:/mnt/wslg/PulseServer.", Detail: "PipeWire: export PIPEWIRE_REMOTE=$XDG_RUNTIME_DIR/pipewire-0\n" +
					"Check it with arecord -d 3 test.wav && aplay test.wav"})
		}
	}
	probeLibraries(&env, env.Forwarded, recorder, app)
	if Loads() {
		env.Input, env.Output = InputReady(), OutputReady()
	} else if recorder != "" && app {
		env.Input = true
	}
	for _, argv := range players("") {
		if _, ok := found(argv[0]); ok && !slices.Contains(env.Players, argv[0]) {
			env.Players = append(env.Players, argv[0])
		}
	}
	env.Available = len(env.Problems) == 0
	return env
}
