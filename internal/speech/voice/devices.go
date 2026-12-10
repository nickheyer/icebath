package voice

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Standard audio capture parameters.
const (
	sampleRate = 16000
	channels   = 1
	sampleBits = 2
	// RMS threshold below which an audio block counts as silence
	silenceRMS = 200
)

// Commands used to check whether the Termux:API Android app is installed.
var termuxProbes = [][]string{{"pm", "list", "packages", "com.termux.api"}, {"cmd", "package", "list", "packages", "com.termux.api"}}

// Notice shown when PortAudio cannot load on Termux but Termux:API recording works.
const termuxRecords = "Recording works through Termux:API, so PortAudio is not needed."

// audio opens the process PortAudio instance.
func audio() (portaudio.Audio, error) {
	return portaudio.Open()
}

// unloadable reports whether this build lacks a PortAudio loader.
func unloadable(err error) bool {
	return errors.Is(err, portaudio.ErrUnsupported)
}

// missingLibrary reports whether the PortAudio shared library is missing.
func missingLibrary(err error) bool {
	_, ok := errors.AsType[*portaudio.LibraryError](err)
	return ok
}

var wslKernel = sync.OnceValue(func() bool {
	data, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
})

func wsl() bool {
	return runtime.GOOS == "linux" && (os.Getenv("WSL_DISTRO_NAME") != "" || wslKernel())
}

func found(name string) (string, bool) {
	path, err := exec.LookPath(name)
	return path, err == nil
}

// Problem describes an audio recording issue and how to fix it.
type Problem struct {
	// Short clause describing the cause, e.g. "icebath is running over SSH without a sound server"
	Cause string
	// Actionable fix sentence, or empty if no user action applies
	Fix string
	// Multi-line command instructions, or empty
	Detail string
}

// captureProblem returns a Problem describing why PortAudio failed to load.
func captureProblem(err error) Problem {
	if proc.Termux() {
		return Problem{Cause: "this build of icebath cannot load PortAudio on Termux", Fix: "Record through Termux:API: run pkg install termux-api, then install " +
			"the Termux:API app for Android."}
	}
	return Problem{Cause: "this build of icebath cannot load PortAudio", Fix: "Use a build of icebath made for this " +
		"computer. Error: " + strings.TrimSuffix(err.Error(), ".") + "."}
}

// portaudioProblem returns a Problem with platform-specific PortAudio installation instructions.
func portaudioProblem() Problem {
	fix := "Install it with sudo apt-get install libportaudio2."
	switch {
	case proc.Termux():
		fix = "Install it with pkg install portaudio."
	case runtime.GOOS == "darwin":
		fix = "Install it with brew install portaudio."
	case runtime.GOOS == "windows":
		fix = "Put portaudio.dll in a folder on PATH, or libportaudio64bit.dll next to icebath.exe."
	}
	return Problem{Cause: "PortAudio is not installed", Fix: fix}
}

// Sentence formats Cause and Fix into a single sentence pair.
func (p Problem) Sentence() string {
	return strings.TrimSpace(strs.Capital(p.Cause) + ". " + p.Fix)
}

// termuxMic returns the path to termux-microphone-record on Termux, or an empty string.
func termuxMic() string {
	if !proc.Termux() {
		return ""
	}
	path, _ := found("termux-microphone-record")
	return path
}

// audible returns host audio and desktop environment variable names needed by helper processes.
func audible() []string {
	names := []string{"XDG_RUNTIME_DIR", "PULSE_SERVER", "PULSE_RUNTIME_PATH", "PULSE_COOKIE", "PIPEWIRE_REMOTE", "PIPEWIRE_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "WSL_DISTRO_NAME", "WSL_INTEROP", "WSLENV", "TERMUX_VERSION",
		"ANDROID_ROOT", "ANDROID_DATA"}
	// Termux API scripts rely on termux-exec via LD_PRELOAD
	if proc.Termux() {
		names = append(names, "LD_PRELOAD")
	}
	return names
}

// output runs a short helper command with audio environment variables and returns its stdout.
func output(argv []string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := proc.Helper(ctx, audible(), argv...)
	cmd.Stdin = nil
	return cmd.Output()
}

// termuxApp reports whether the Termux:API Android app is installed, falling back to PATH if probes fail.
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

func termuxCapture() bool {
	return termuxMic() != "" && termuxApp()
}

// pulseSockets returns candidate PulseAudio and PipeWire Unix socket paths.
func pulseSockets() []string {
	var out []string
	for _, part := range strings.Split(os.Getenv("PULSE_SERVER"), ";") {
		if p := strings.TrimSpace(part); strings.HasPrefix(p, "unix:") {
			out = append(out, strings.TrimPrefix(p, "unix:"))
		}
	}
	if dir := os.Getenv("PULSE_RUNTIME_PATH"); dir != "" {
		out = append(out, filepath.Join(dir, "native"))
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		out = append(out, filepath.Join(xdg, "pulse", "native"), filepath.Join(xdg, "pipewire-0"))
	}
	return out
}

// pulseReachable reports whether any candidate sound server socket accepts connections.
func pulseReachable() bool {
	for _, path := range pulseSockets() {
		if info, err := os.Stat(path); err != nil || info.Mode()&fs.ModeSocket == 0 {
			continue
		}
		if conn, err := httpx.Dialing(&net.Dialer{Timeout: 500 * time.Millisecond})(context.Background(), "unix", path); err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// Environment describes local audio capture and playback readiness.
type Environment struct {
	Available bool
	// Blocking issues ordered by priority
	Problems []Problem
	Notices  []string
}

// Error when termux-microphone-record exists without the Termux:API app.
var termuxAppProblem = Problem{Cause: "the Termux:API Android app is not installed", Fix: "Install or update the Termux:API app."}

// probeLibraries checks PortAudio availability and records blocking problems or fallback notices.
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
	pa, err := audio()
	if err != nil {
		switch {
		case unloadable(err):
			outcome(termuxRecords, captureProblem(err), "", true)
		case missingLibrary(err):
			outcome(termuxRecords, portaudioProblem(), "", true)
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

// Detect checks local audio capture and playback readiness.
func Detect() Environment {
	env := Environment{}
	recorder, app := termuxMic(), termuxApp()
	forwarded := os.Getenv("PULSE_SERVER") != "" || os.Getenv("PIPEWIRE_REMOTE") != "" || pulseReachable()
	report := func(notice string, problem Problem) {
		if forwarded {
			env.Notices = append(env.Notices, notice)
		} else {
			env.Problems = append(env.Problems, problem)
		}
	}
	if os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "" {
		report("icebath is running over SSH and can reach a PulseAudio or PipeWire sound server.",
			Problem{Cause: "icebath is running over SSH without access to a sound server", Fix: "Point PULSE_SERVER at your local sound server.",
				Detail: "export XDG_RUNTIME_DIR=/run/user/$(id -u)\nexport PULSE_SERVER=unix:$XDG_RUNTIME_DIR/pulse/native"})
	}
	if terminal.InContainer() {
		report("icebath is running in a container with host sound forwarding active.",
			Problem{Cause: "icebath is running in a container without sound devices", Fix: "Forward the host sound server socket into the container.",
				Detail: "PulseAudio: -v $XDG_RUNTIME_DIR/pulse/native:$XDG_RUNTIME_DIR/pulse/native -e PULSE_SERVER=unix:$XDG_RUNTIME_DIR/pulse/native\n" +
					"PipeWire: -e PIPEWIRE_REMOTE=$XDG_RUNTIME_DIR/pipewire-0"})
	}
	if wsl() {
		switch {
		case forwarded:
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
	probeLibraries(&env, forwarded, recorder, app)
	env.Available = len(env.Problems) == 0
	return env
}

// audioLoads reports whether PortAudio initializes cleanly.
func audioLoads() bool {
	_, err := audio()
	return err == nil
}

// captureMissing returns a Problem if PortAudio fails to load, or nil.
func captureMissing() *Problem {
	_, err := audio()
	var p Problem
	switch {
	case err == nil:
		return nil
	case unloadable(err):
		p = captureProblem(err)
	case missingLibrary(err):
		p = portaudioProblem()
	default:
		p = Problem{Cause: "the sound system failed to start", Fix: "Error: " + strings.TrimSuffix(err.Error(), ".") + "."}
	}
	return &p
}

// wslPowershell reports whether WSL can play speech via PowerShell and ffmpeg without PulseAudio.
func wslPowershell() bool {
	if !wsl() {
		return false
	}
	_, ps := found("powershell.exe")
	_, ff := found("ffmpeg")
	return ps && ff
}

// inputRate returns the default microphone sample rate, or 16 kHz if unavailable.
func inputRate(pa portaudio.Audio) int {
	if info, err := pa.Device(nil, portaudio.Input); err == nil && info.DefaultSampleRate > 0 && !math.IsInf(info.DefaultSampleRate, 1) {
		return int(math.RoundToEven(info.DefaultSampleRate))
	}
	return sampleRate
}

// Hearing describes whether voice input can record and transcribe audio on this machine.
type Hearing struct {
	// Local recording problem, or nil if recording works
	Recording *Problem
	// Server-side recognition problem, or nil if transcription works
	Recognition *speechv1.Hindrance
	// Informational notices about local audio setup
	Notices []string
}

// Ready reports whether both recording and transcription are available.
func (h Hearing) Ready() bool {
	return h.Recording == nil && h.Recognition == nil
}

// Fix formats an actionable remediation sentence for a recognition hindrance using the settings row label.
func Fix(h *speechv1.Hindrance, row string) string {
	switch h.GetLack() {
	case speechv1.Lack_LACK_INSTALL:
		return "Install it from " + row + "."
	case speechv1.Lack_LACK_KEY:
		return "Set its API key in " + row + "."
	case speechv1.Lack_LACK_SIGN_IN:
		return "Sign in via " + row + "."
	case speechv1.Lack_LACK_PROGRAM:
		return "Install it with " + h.GetInstall() + "."
	case speechv1.Lack_LACK_BUILD:
		return "Select another service in " + row + "."
	case speechv1.Lack_LACK_SETUP:
		return "Set it up in " + row + "."
	case speechv1.Lack_LACK_SWITCH:
		return "Enable it in " + row + "."
	case speechv1.Lack_LACK_SERVICE:
		return "Set one up in " + row + "."
	}
	return ""
}

// Hears checks whether local recording and server recognition are ready given the voice settings and record key.
func Hears(reply *speechv1.VoiceReply, key string) Hearing {
	h := Hearing{Recognition: reply.GetRecognition().GetHindrance()}
	env := Detect()
	h.Notices = env.Notices
	switch {
	case len(env.Problems) > 0:
		h.Recording = &env.Problems[0]
	case !audioLoads() && !termuxCapture():
		h.Recording = captureMissing()
	case key == "":
		h.Recording = &Problem{Cause: "no record key is set", Fix: "Set a shortcut in Record key."}
	}
	return h
}

// Microphone describes a local audio input device and its wake_word.input_device config value.
type Microphone struct {
	Name, Host string
	// Whether this is the system default input device
	Default bool
	// Device name, qualified with host API when multiple devices share the same name
	Value string
}

// Microphones returns available local input devices in system order.
func Microphones() ([]Microphone, error) {
	pa, err := audio()
	if err != nil {
		if p := captureMissing(); p != nil {
			return nil, errors.New(p.Sentence())
		}
		return nil, err
	}
	devices, err := pa.Devices()
	if err != nil {
		return nil, err
	}
	fallback := -1
	if d, err := pa.Device(nil, portaudio.Input); err == nil {
		fallback = d.Index
	}
	names := map[string]int{}
	var out []Microphone
	for _, d := range devices {
		if d.MaxInputChannels < 1 {
			continue
		}
		host := ""
		if api, err := pa.HostAPI(d.HostAPI); err == nil {
			host = api.Name
		}
		names[d.Name]++
		out = append(out, Microphone{Name: d.Name, Host: host, Default: d.Index == fallback, Value: d.Name})
	}
	for i, m := range out {
		if names[m.Name] > 1 && m.Host != "" {
			out[i].Value = m.Name + ", " + m.Host
		}
	}
	return out, nil
}
