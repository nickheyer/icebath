package meet

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// macOS virtual audio device used to route bot speech into Chrome.
const blackHole = "BlackHole 2ch"

// Timeout for audio system CLI commands.
const bridgeLimit = 10 * time.Second

// Virtual microphone bridge for routing speech into the browser (PulseAudio on Linux, BlackHole on macOS).
type bridge struct {
	// Playback sink and corresponding microphone source names.
	sink, source string
	// Loaded PulseAudio module IDs in creation order.
	modules []int
}

// ModulePrefix is the PulseAudio module name prefix used to identify icebath Meet audio devices.
const ModulePrefix = "icebath_meet"

// Matches characters replaced when sanitizing a profile name for PulseAudio.
var moduleName = regexp.MustCompile(`[^a-z0-9_]+`)

// Matches an AVFoundation audio device entry from ffmpeg output.
var deviceLine = regexp.MustCompile(`\[(\d+)\]\s+(.+)$`)

// Matches an AudioToolbox device entry from ffmpeg output.
var toolboxLine = regexp.MustCompile(`\[(\d+)\]\s+(.*),\s*[^,]*$`)

// Runs an audio utility command with a timeout and returns its trimmed output.
func audioCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bridgeLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	text := strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return text, fmt.Errorf("%s is not installed.", name)
		}
		return text, fmt.Errorf("%s failed: %s", name, strings.TrimSuffix(firstLine(text, err.Error()), "."))
	}
	return text, nil
}

// Returns the first non-empty line of text, or fallback.
func firstLine(text, fallback string) string {
	if line, _, _ := strings.Cut(strings.TrimSpace(text), "\n"); line != "" {
		return line
	}
	return fallback
}

// DeviceMissing returns a reason why virtual microphone routing is unavailable, or an empty string if ready.
func DeviceMissing(ctx context.Context) string {
	switch runtime.GOOS {
	case "linux":
		for _, program := range []string{"pactl", "paplay"} {
			if _, err := exec.LookPath(program); err != nil {
				return program + " is not installed. Install pulseaudio-utils (or pipewire-pulse)."
			}
		}
		if _, err := audioCommand(ctx, "pactl", "info"); err != nil {
			return "Audio server unavailable (PulseAudio or PipeWire is not running)."
		}
		return ""
	case "darwin":
		out, err := audioCommand(ctx, "system_profiler", "SPAudioDataType")
		if err != nil {
			return "Cannot read macOS audio devices: " + err.Error()
		}
		if !strings.Contains(out, "BlackHole") {
			return "BlackHole is not installed. Install it with brew install blackhole-2ch, then select BlackHole 2ch as the sound input in System Settings."
		}
		return ""
	}
	return "Virtual microphones are only supported on Linux and macOS; speaking through the call page instead."
}

// Creates and configures the virtual microphone bridge for a profile.
func setUp(ctx context.Context, profile string) (*bridge, error) {
	if missing := DeviceMissing(ctx); missing != "" {
		return nil, errors.New(missing)
	}
	if runtime.GOOS == "darwin" {
		return &bridge{sink: blackHole, source: blackHole}, nil
	}
	name := ModulePrefix + "_" + strings.Trim(moduleName.ReplaceAllString(strings.ToLower(profile), "_"), "_")
	b := &bridge{sink: name + "_sink", source: name + "_src"}
	out, err := audioCommand(ctx, "pactl", "load-module", "module-null-sink", "sink_name="+b.sink,
		"sink_properties=device.description=IcebathMeetSink")
	if err != nil {
		return nil, err
	}
	sink, err := moduleID(out)
	if err != nil {
		return nil, err
	}
	b.modules = append(b.modules, sink)
	out, err = audioCommand(ctx, "pactl", "load-module", "module-virtual-source", "source_name="+b.source, "master="+b.sink+".monitor")
	if err != nil {
		b.tearDown()
		return nil, err
	}
	source, err := moduleID(out)
	if err != nil {
		b.tearDown()
		return nil, err
	}
	b.modules = append(b.modules, source)
	return b, nil
}

// Parses the PulseAudio module ID from pactl load-module output.
func moduleID(out string) (int, error) {
	fields := strings.Fields(firstLine(out, ""))
	if len(fields) == 0 {
		return 0, errors.New("pactl load-module returned no module ID.")
	}
	id, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil {
		return 0, fmt.Errorf("pactl load-module returned invalid module ID %q.", strings.TrimSpace(out))
	}
	return id, nil
}

// Unloads bridge audio modules in reverse creation order.
func (b *bridge) tearDown() {
	if b == nil {
		return
	}
	for i := len(b.modules) - 1; i >= 0; i-- {
		audioCommand(context.Background(), "pactl", "unload-module", strconv.Itoa(b.modules[i]))
	}
	b.modules = nil
}

// Leftover returns IDs of loaded PulseAudio modules created by icebath Meet.
func Leftover(ctx context.Context) []int {
	if runtime.GOOS != "linux" {
		return nil
	}
	out, err := audioCommand(ctx, "pactl", "list", "short", "modules")
	if err != nil {
		return nil
	}
	var ids []int
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.Contains(line, ModulePrefix+"_") {
			continue
		}
		if id, err := strconv.Atoi(fields[0]); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// Unload removes PulseAudio modules by ID.
func Unload(ctx context.Context, ids []int) error {
	var errs []error
	for _, id := range ids {
		if _, err := audioCommand(ctx, "pactl", "unload-module", strconv.Itoa(id)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Finds the ffmpeg AudioToolbox or AVFoundation index for the named audio device, defaulting to "0".
func deviceIndex(ctx context.Context, ffmpeg, name string) string {
	ctx, cancel := context.WithTimeout(ctx, bridgeLimit)
	defer cancel()
	want := strings.ToLower(strings.TrimSpace(name))
	find := func(out []byte, pattern *regexp.Regexp) (string, bool) {
		for line := range strings.SplitSeq(string(out), "\n") {
			if m := pattern.FindStringSubmatch(strings.TrimRight(line, "\r")); m != nil && strings.ToLower(strings.TrimSpace(m[2])) == want {
				return m[1], true
			}
		}
		return "", false
	}
	// Feed brief silence so ffmpeg opens AudioToolbox and prints available devices.
	out, _ := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-f", "lavfi", "-i", "anullsrc=r=24000:cl=mono", "-t", "0.05", "-f",
		"audiotoolbox", "-list_devices", "true", "-").CombinedOutput()
	if index, ok := find(out, toolboxLine); ok {
		return index
	}
	out, _ = exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-f", "avfoundation", "-list_devices", "true", "-i", "").CombinedOutput()
	if index, ok := find(out, deviceLine); ok {
		return index
	}
	return "0"
}
