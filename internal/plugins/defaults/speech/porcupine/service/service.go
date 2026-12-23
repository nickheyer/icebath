// Package service implements local wake-word detection via the pvporcupine native library.
package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rs/zerolog/log"

	settings "github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/porcupine/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/native"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Waking: []speech.Engine{{
		Name: config.Name, Title: "Porcupine", About: "Detects fixed keywords, requires a free Picovoice key",
		Rank: 3, KeyEnv: config.KeyEnv, KeyLink: config.KeyLink, Extra: config.Extra,
		Supported: func(sp *speech.Speech) bool {
			reason, known := sp.Packages().ExtraUnsupported(config.Extra)
			if !known || reason != "" {
				return false
			}
			_, err := probed()
			return err == nil
		},
		Installed: func(sp *speech.Speech, _ map[string]string) bool {
			_, ok := sp.Packages().ExtraModule(config.Extra, "pvporcupine")
			return ok
		},
		New: open,
	}}})
}

// reinstall is the slash command that installs Porcupine again.
const reinstall = "/wake install " + config.Name

// statuses maps Picovoice C status codes to error descriptions.
var statuses = []string{"success", "out of memory", "I/O error", "invalid argument", "stop iteration", "key error", "invalid state", "runtime error",
	"activation error", "activation limit reached", "activation throttled", "activation refused"}

// failure represents a Porcupine C API error with its status code and error stack.
type failure struct {
	status  int32
	message string
	stack   []string
}

func (f *failure) Error() string {
	text := f.message
	if f.status != 0 {
		name := fmt.Sprintf("status %d", f.status)
		if f.status > 0 && int(f.status) < len(statuses) {
			name = statuses[f.status]
		}
		text += " (" + name + ")"
	}
	if len(f.stack) > 0 {
		text += ":"
		for i, line := range f.stack {
			text += fmt.Sprintf("\n  [%d] %s", i, line)
		}
	}
	return text
}

// piCores returns the Raspberry Pi core name of a /proc/cpuinfo CPU part ID, or false for a part that is not one.
func piCores(part string) (string, bool) {
	switch part {
	case "0xb76":
		return "arm11", true
	case "0xd03":
		return "cortex-a53", true
	case "0xd08":
		return "cortex-a72", true
	case "0xd0b":
		return "cortex-a76", true
	}
	return "", false
}

// piMachines reports whether machine is a Raspberry Pi core with Porcupine builds, including the 64-bit builds.
func piMachines(machine string) bool {
	switch machine {
	case "arm11", "cortex-a53", "cortex-a72", "cortex-a76", "cortex-a53-aarch64", "cortex-a72-aarch64", "cortex-a76-aarch64":
		return true
	}
	return false
}

// uname returns the machine architecture from uname -m, falling back to runtime.GOARCH.
func uname() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := proc.Helper(ctx, nil, "uname", "-m").Output()
	if machine := strings.TrimSpace(string(out)); err == nil && machine != "" {
		return machine
	}
	return runtime.GOARCH
}

// platform holds the Picovoice platform and machine names identified for the current host.
type platform struct {
	system  string
	machine string
}

// probed caches the host processor probe so engine listings and opens do not repeat /proc/cpuinfo reads or warnings.
var probed = sync.OnceValues(func() (platform, error) {
	s, m, err := host()
	return platform{system: s, machine: m}, err
})

// host maps the current OS and architecture to Picovoice platform and machine names.
func host() (string, string, error) {
	switch runtime.GOOS {
	case "darwin":
		return "Darwin", strings.ReplaceAll(runtime.GOARCH, "amd64", "x86_64"), nil
	case "windows":
		return "Windows", cmp.Or(map[string]string{"amd64": "AMD64", "arm64": "ARM64", "386": "x86"}[runtime.GOARCH], strings.ToUpper(runtime.GOARCH)), nil
	case "linux", "android":
	default:
		system := map[string]string{"freebsd": "FreeBSD", "openbsd": "OpenBSD", "netbsd": "NetBSD", "dragonfly": "DragonFly", "solaris": "SunOS",
			"illumos": "SunOS", "aix": "AIX"}[runtime.GOOS]
		return "", "", fmt.Errorf("Porcupine is unsupported on %s.", cmp.Or(system, strs.Capital(runtime.GOOS)))
	}
	machine := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if machine == "" {
		machine = uname()
	}
	suffix := ""
	switch machine {
	case "x86_64":
		return "Linux", machine, nil
	case "aarch64", "armv7l", "armv6l":
		if strconv.IntSize == 64 {
			suffix = "-" + machine
		}
	default:
		return "", "", fmt.Errorf("Porcupine does not support %s processors.", machine)
	}
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return "", "", fmt.Errorf("Failed to identify processor: %w", err)
	}
	info := strings.ToValidUTF8(string(raw), "�")
	part, found := "", false
	for _, line := range strings.Split(info, "\n") {
		if strings.Contains(line, "CPU part") {
			fields := strings.Fields(line)
			part, found = strings.ToLower(fields[len(fields)-1]), true
			break
		}
	}
	if !found {
		return "", "", errors.New("Failed to identify processor: /proc/cpuinfo missing CPU part entry.")
	}
	if core, ok := piCores(part); ok {
		return "Linux", core + suffix, nil
	}
	if machine == "armv7l" {
		log.Warn().Msgf("Device (CPU part %s) is not officially supported by Picovoice; falling back to the armv6 library", part)
		return "Linux", "arm11", nil
	}
	return "", "", fmt.Errorf("Porcupine does not support processor CPU part %s.", part)
}

func unsupported(system, machine string) error {
	return fmt.Errorf("Porcupine is unsupported on %s (%s).", system, machine)
}

// library returns the host's library path in the package
func library(dir, system, machine string) (string, error) {
	switch {
	case system == "Darwin" && (machine == "x86_64" || machine == "arm64"):
		return filepath.Join(dir, "lib", "mac", machine, "libpv_porcupine.dylib"), nil
	case system == "Linux" && machine == "x86_64":
		return filepath.Join(dir, "lib", "linux", "x86_64", "libpv_porcupine.so"), nil
	case system == "Linux" && piMachines(machine):
		return filepath.Join(dir, "lib", "raspberry-pi", machine, "libpv_porcupine.so"), nil
	case system == "Windows" && (strings.EqualFold(machine, "amd64") || strings.EqualFold(machine, "arm64")):
		return filepath.Join(dir, "lib", "windows", strings.ToLower(machine), "libpv_porcupine.dll"), nil
	}
	return "", unsupported(system, machine)
}

// keywords maps built-in keyword names to their .ppn file paths for the host platform.
func keywords(dir, system, machine string) (map[string]string, error) {
	subdir := ""
	switch {
	case system == "Darwin":
		subdir = "mac"
	case system == "Linux" && machine == "x86_64":
		subdir = "linux"
	case system == "Linux" && piMachines(machine):
		subdir = "raspberry-pi"
	case system == "Windows":
		subdir = "windows"
	default:
		return nil, unsupported(system, machine)
	}
	folder := filepath.Join(dir, "resources", "keyword_files", subdir)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, fmt.Errorf("Failed to read Porcupine keyword directory: %w", err)
	}
	out := map[string]string{}
	for _, entry := range entries {
		out[strings.Split(entry.Name(), "_")[0]] = filepath.Join(folder, entry.Name())
	}
	return out, nil
}

// Keywords returns config options for built-in Porcupine keywords in alphabetical order.
func Keywords(installed *packages.Packages) func(values *settings.Config) []settings.Option {
	return func(*settings.Config) []settings.Option {
		dir, ok := installed.ExtraModule(config.Extra, "pvporcupine")
		if !ok {
			return nil
		}
		p, err := probed()
		if err != nil {
			return nil
		}
		builtin, err := keywords(dir, p.system, p.machine)
		if err != nil {
			return nil
		}
		options := make([]settings.Option, 0, len(builtin))
		for _, name := range slices.Sorted(maps.Keys(builtin)) {
			options = append(options, settings.Option{Value: name, About: "Built-in keyword"})
		}
		return options
	}
}

// models lists .pv acoustic model files in lib/common, prioritizing files sharing underscore-separated name tokens with the keyword file.
func models(dir, keyword string) ([]string, error) {
	found, err := filepath.Glob(filepath.Join(dir, "lib", "common", "*.pv"))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("No .pv model file found in %s/lib/common. Reinstall Porcupine with %s.", dir, reinstall)
	}
	slices.Sort(found)
	parts := func(path string) []string {
		return strings.Split(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "_")
	}
	named := parts(keyword)
	shares := func(path string) bool {
		return slices.ContainsFunc(parts(path), func(part string) bool { return slices.Contains(named, part) })
	}
	slices.SortStableFunc(found, func(a, b string) int {
		switch sa, sb := shares(a), shares(b); {
		case sa && !sb:
			return -1
		case sb && !sa:
			return 1
		}
		return 0
	})
	return found, nil
}

// file reports whether a keyword is a file path rather than a built in keyword
func file(keyword string) bool {
	if strings.ContainsRune(keyword, os.PathSeparator) {
		return true
	}
	for _, ext := range []string{".onnx", ".tflite", ".ppn"} {
		if strings.HasSuffix(keyword, ext) {
			return true
		}
	}
	return keyword != "" && fsx.Exists(keyword)
}

// need returns an error if path does not exist, formatting the path with shown.
func need(path, shown, what string) error {
	if !fsx.Exists(path) {
		return fmt.Errorf("Missing %s at %s.", what, shown)
	}
	return nil
}

// open initializes the Porcupine engine with the access key, keyword file, and configured sensitivity.
func open(ctx context.Context, wake *speech.Wake) (speech.Hotword, error) {
	if _, ok := wake.Speech.Packages().ExtraPython(config.Extra); !ok {
		return nil, errors.New("Porcupine is not installed. Install it with " + reinstall + ".")
	}
	dir, ok := wake.Speech.Packages().ExtraModule(config.Extra, "pvporcupine")
	if !ok {
		return nil, errors.New("Porcupine is missing the pvporcupine package. Reinstall it with " + reinstall + ".")
	}
	p, err := probed()
	if err != nil {
		return nil, err
	}
	builtin, err := keywords(dir, p.system, p.machine)
	if err != nil {
		return nil, err
	}
	access := strings.TrimSpace(wake.Getenv(config.KeyEnv))
	if access == "" {
		return nil, errors.New("Porcupine requires a Picovoice access key on the computer that listens. Create a free key at " + config.KeyLink +
			" and set " + config.KeyEnv + " in that computer's keys file.")
	}
	keyword := wake.Setting(config.Keyword)
	if keyword == "" {
		names := slices.Sorted(maps.Keys(builtin))
		if len(names) == 0 {
			return nil, errors.New("No keyword is set and no built-in keywords exist for this platform. Set " + config.Keyword +
				" to a .ppn file in /settings.")
		}
		keyword = names[0]
	}
	path, shown := fsx.ExpandHome(keyword), keyword
	if !file(keyword) {
		if path, ok = builtin[keyword]; !ok {
			names := slices.Sorted(maps.Keys(builtin))
			return nil, fmt.Errorf("Unknown Porcupine keyword %q. Choose a built-in keyword (%s), or set %s to a .ppn file path in "+
				"/settings.", keyword, strings.Join(names, ", "), config.Keyword)
		}
		shown = path
	}
	lib, err := library(dir, p.system, p.machine)
	if err != nil {
		return nil, err
	}
	for _, missing := range []error{need(lib, lib, "Porcupine library"), need(path, shown, "keyword file")} {
		if missing != nil {
			return nil, missing
		}
	}
	candidates, err := models(dir, path)
	if err != nil {
		return nil, err
	}
	// Retry remaining acoustic models when Porcupine rejects a language mismatch with invalidArgument.
	sens := float32(min(1.0, max(0.0, wake.Sensitivity)))
	var refused error
	for _, model := range candidates {
		e, err := create(access, lib, model, path, sens)
		if err == nil {
			return e, nil
		}
		if f, ok := errors.AsType[*failure](err); !ok || f.status != invalidArgument {
			return nil, err
		}
		log.Debug().Err(err).Str("model", model).Msg("Porcupine rejected acoustic model for keyword; trying next candidate")
		refused = err
	}
	return nil, refused
}

// invalidArgument is the Porcupine status code for incompatible model or keyword arguments.
const invalidArgument = 3

// engine wraps a native Porcupine instance.
type engine struct {
	mu      sync.Mutex
	handle  uintptr
	process func(handle uintptr, pcm *int16, result *int32) int32
	remove  func(handle uintptr)
	stack   func(stack *uintptr, depth *int32) int32
	free    func(stack uintptr)
	length  int
}

func create(key, library, model, keyword string, sensitivity float32) (*engine, error) {
	lib, err := native.Open(library, false)
	if err != nil {
		return nil, err
	}
	e := &engine{}
	var (
		sdk    func(name *byte)
		init   func(key, model, device *byte, count int32, keywords *uintptr, sensitivities *float32, handle *uintptr) int32
		length func() int32
	)
	if err := lib.BindAll(map[string]any{"pv_set_sdk": &sdk, "pv_porcupine_init": &init, "pv_porcupine_frame_length": &length,
		"pv_porcupine_process": &e.process, "pv_porcupine_delete": &e.remove, "pv_get_error_stack": &e.stack, "pv_free_error_stack": &e.free}); err != nil {
		return nil, err
	}
	var held [][]byte
	sdk(native.Chars(&held, "python"))
	path := native.CString(keyword)
	paths := []uintptr{uintptr(unsafe.Pointer(&path[0])), 0}
	sensitivities := []float32{sensitivity, 0}
	status := init(native.Chars(&held, key), native.Chars(&held, model), native.Chars(&held, "best"), 1, &paths[0], &sensitivities[0], &e.handle)
	runtime.KeepAlive(held)
	runtime.KeepAlive(path)
	if status != 0 {
		return nil, e.failed(status, "Initialization failed")
	}
	e.length = int(length())
	return e, nil
}

// failed reads and frees the Porcupine native error stack for status and message.
func (e *engine) failed(status int32, message string) error {
	var at uintptr
	var depth int32
	if code := e.stack(&at, &depth); code != 0 {
		return &failure{status: code, message: "Unable to get Porcupine error state"}
	}
	var stack []string
	for i := range int(depth) {
		stack = append(stack, native.GoString(native.PointerAt(at, i)))
	}
	e.free(at)
	return &failure{status: status, message: message, stack: stack}
}

func (e *engine) FrameLength() int { return e.length }

// Process feeds one audio frame and reports whether the wake keyword was detected.
func (e *engine) Process(frame []int16) (bool, error) {
	if len(frame) != e.length {
		return false, fmt.Errorf("Invalid frame length: expected %d, got %d", e.length, len(frame))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.handle == 0 {
		return false, errors.New("Porcupine engine is closed")
	}
	var result int32
	if status := e.process(e.handle, unsafe.SliceData(frame), &result); status != 0 {
		return false, e.failed(status, "Processing failed")
	}
	return result >= 0, nil
}

func (e *engine) Reset() error { return nil }

func (e *engine) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.handle != 0 {
		e.remove(e.handle)
		e.handle = 0
	}
}
