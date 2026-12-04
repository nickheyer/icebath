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

// Virtual audio device of macOS the bot's voice goes into, which macOS takes as the input of Chrome once a person chose it
const blackHole = "BlackHole 2ch"

// Longest one command of the audio system takes
const bridgeLimit = 10 * time.Second

// A virtual microphone of this computer the bot's voice goes into: on Linux a PulseAudio null sink and a virtual source on its monitor,
// loaded for the call and unloaded after it. On macOS BlackHole, which a user installs
type bridge struct {
	// Sink the voice is played into, and the source Chrome takes as its microphone
	sink, source string
	// Modules loaded, unloaded newest first
	modules []int
}

// Name the modules of a profile's call start with, which an uninstall finds left ones by
const ModulePrefix = "icebath_meet"

// Characters of a profile's name that a module name keeps
var moduleName = regexp.MustCompile(`[^a-z0-9_]+`)

// A device ffmpeg lists among those of AVFoundation: its index and its name
var deviceLine = regexp.MustCompile(`\[(\d+)\]\s+(.+)$`)

// A CoreAudio device the AudioToolbox output of ffmpeg lists: its index, its name and, after the last comma, its UID
var toolboxLine = regexp.MustCompile(`\[(\d+)\]\s+(.*),\s*[^,]*$`)

// Runs a program of the audio system and gives its output, an error with what it said when it fails
func audioCommand(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bridgeLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	text := strings.TrimSpace(strings.ToValidUTF8(string(out), "�"))
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return text, fmt.Errorf("%s is not on this computer.", name)
		}
		return text, fmt.Errorf("%s failed: %s", name, strings.TrimSuffix(firstLine(text, err.Error()), "."))
	}
	return text, nil
}

// First line of the text, otherwise the fallback
func firstLine(text, fallback string) string {
	if line, _, _ := strings.Cut(strings.TrimSpace(text), "\n"); line != "" {
		return line
	}
	return fallback
}

// What keeps this computer from giving the bot a virtual microphone, empty when nothing does
func DeviceMissing(ctx context.Context) string {
	switch runtime.GOOS {
	case "linux":
		for _, program := range []string{"pactl", "paplay"} {
			if _, err := exec.LookPath(program); err != nil {
				return program + " is not on this computer. Install pulseaudio-utils (pipewire-pulse gives the same programs)."
			}
		}
		if _, err := audioCommand(ctx, "pactl", "info"); err != nil {
			return "No PulseAudio or PipeWire server answers on this computer: " + err.Error()
		}
		return ""
	case "darwin":
		out, err := audioCommand(ctx, "system_profiler", "SPAudioDataType")
		if err != nil {
			return "This Mac's audio devices can't be read: " + err.Error()
		}
		if !strings.Contains(out, "BlackHole") {
			return "BlackHole is not installed. Install it with brew install blackhole-2ch, then choose BlackHole 2ch as the input in System " +
				"Settings, Sound."
		}
		return ""
	}
	return "icebath only supports a virtual microphone on Linux and macOS, so the bot speaks through the call page here."
}

// Sets the virtual microphone up for a call of the profile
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

// Module id pactl load-module prints as the last word of its first line
func moduleID(out string) (int, error) {
	fields := strings.Fields(firstLine(out, ""))
	if len(fields) == 0 {
		return 0, errors.New("pactl load-module did not return a module.")
	}
	id, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil {
		return 0, fmt.Errorf("pactl load-module returned %q, which is not a module id.", strings.TrimSpace(out))
	}
	return id, nil
}

// Unloads what the bridge loaded, newest first, never failing
func (b *bridge) tearDown() {
	if b == nil {
		return
	}
	for i := len(b.modules) - 1; i >= 0; i-- {
		audioCommand(context.Background(), "pactl", "unload-module", strconv.Itoa(b.modules[i]))
	}
	b.modules = nil
}

// Modules of calls of any profile still loaded, by their ids, as an uninstall or a stop after a crash finds them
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

// Unloads modules of calls by their ids
func Unload(ctx context.Context, ids []int) error {
	var errs []error
	for _, id := range ids {
		if _, err := audioCommand(ctx, "pactl", "unload-module", strconv.Itoa(id)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Index the AudioToolbox output of ffmpeg takes for the device of the name: among every CoreAudio device, as that output lists them,
// else among the inputs AVFoundation lists, as alpha read it; 0 when neither lists it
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
	// The output lists its devices as it opens, so it is handed a moment of silence to open with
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
