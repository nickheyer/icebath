package packages

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Auto selects the best supported backend for the current hardware.
const Auto = "auto"

// Build describes a llama.cpp release archive pattern for a target platform.
type Build struct {
	Prefix, Toolkit, Suffix string
	// Include companion toolkit runtime archive alongside the server binary.
	Runtime bool
}

// infix returns the platform and toolkit archive infix.
func (b Build) infix(toolkit string) string {
	return b.Prefix + toolkit + b.Suffix
}

// Backend defines a llama.cpp hardware backend package and supported targets.
type Backend struct {
	// Config/CLI identifier and package name.
	Name, Package string
	// Display title and short option description.
	Title, About string
	// True if this backend requires a GPU device at runtime.
	GPU bool
	// Supported target builds.
	Builds map[string]Build
	// Required system library name checked via Library, or empty.
	Needs string
}

// Backends lists all supported llama.cpp backends in package registration order.
var Backends = []Backend{
	{Name: "cpu", Package: "llamacpp-cpu", Title: "CPU", About: "Run local models on the CPU", Builds: map[string]Build{
		"darwin-arm64": {Prefix: "macos-arm64"}, "darwin-x64": {Prefix: "macos-x64"}, "linux-arm64": {Prefix: "ubuntu-arm64"},
		"linux-arm64-bionic": {Prefix: "android-arm64"}, "linux-x64": {Prefix: "ubuntu-x64"}, "win32-arm64": {Prefix: "win-cpu-arm64"},
		"win32-x64": {Prefix: "win-cpu-x64"}}},
	{Name: "cuda", Package: "llamacpp-cuda", Title: "CUDA 13", About: "Run local models on NVIDIA GPUs with a CUDA 13 driver", GPU: true,
		Needs: "cuda", Builds: map[string]Build{
			"linux-arm64": {Prefix: "ubuntu-cuda-", Toolkit: "13.4", Suffix: "-arm64", Runtime: true},
			"linux-x64":   {Prefix: "ubuntu-cuda-", Toolkit: "13.4", Suffix: "-x64", Runtime: true},
			"win32-arm64": {Prefix: "win-cuda-", Toolkit: "13.4", Suffix: "-arm64", Runtime: true},
			"win32-x64":   {Prefix: "win-cuda-", Toolkit: "13.4", Suffix: "-x64", Runtime: true}}},
	{Name: "cuda12", Package: "llamacpp-cuda12", Title: "CUDA 12", About: "Run local models on NVIDIA GPUs with a CUDA 12 driver",
		GPU: true, Needs: "cuda", Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-cuda-", Toolkit: "12.8", Suffix: "-x64", Runtime: true},
			"win32-x64": {Prefix: "win-cuda-", Toolkit: "12.4", Suffix: "-x64", Runtime: true}}},
	{Name: "vulkan", Package: "llamacpp-vulkan", Title: "Vulkan", About: "Run local models on GPUs with a Vulkan driver", GPU: true,
		Needs: "vulkan", Builds: map[string]Build{
			"linux-arm64": {Prefix: "ubuntu-vulkan-arm64"}, "linux-x64": {Prefix: "ubuntu-vulkan-x64"},
			"win32-arm64": {Prefix: "win-vulkan-arm64"}, "win32-x64": {Prefix: "win-vulkan-x64"}}},
	{Name: "hip", Package: "llamacpp-hip", Title: "ROCm", About: "Run local models on AMD GPUs via ROCm", GPU: true, Needs: "rocm",
		Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-rocm-", Toolkit: "10.0", Suffix: "-x64"},
			"win32-x64": {Prefix: "win-rocm-", Toolkit: "10.0", Suffix: "-x64"}}},
	{Name: "metal", Package: "llamacpp-metal", Title: "Metal", About: "Run local models on Apple GPUs via Metal", GPU: true, Builds: map[string]Build{
		"darwin-arm64": {Prefix: "macos-arm64"}, "darwin-x64": {Prefix: "macos-x64"}}},
	{Name: "sycl", Package: "llamacpp-sycl", Title: "SYCL", About: "Run local models on Intel GPUs via oneAPI", GPU: true,
		Needs: "levelzero", Builds: map[string]Build{"linux-x64": {Prefix: "ubuntu-sycl-fp16-x64"}, "win32-x64": {Prefix: "win-sycl-x64"}}},
	{Name: "sycl-fp32", Package: "llamacpp-sycl-fp32", Title: "SYCL FP32",
		About: "Run local models on Intel GPUs via oneAPI in FP32", GPU: true, Needs: "levelzero",
		Builds: map[string]Build{"linux-x64": {Prefix: "ubuntu-sycl-fp32-x64"}}},
	{Name: "openvino", Package: "llamacpp-openvino", Title: "OpenVINO", About: "Run local models on Intel CPUs, GPUs, and NPUs",
		Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-openvino-", Toolkit: "2026.4.1", Suffix: "-x64"},
			"win32-x64": {Prefix: "win-openvino-", Toolkit: "2026.4.1", Suffix: "-x64"}}},
	{Name: "opencl", Package: "llamacpp-opencl", Title: "Adreno", About: "Run local models on Adreno GPUs in Snapdragon laptops",
		GPU: true, Needs: "opencl", Builds: map[string]Build{"win32-arm64": {Prefix: "win-opencl-adreno-arm64"}}},
	{Name: "snapdragon", Package: "llamacpp-snapdragon", Title: "Snapdragon", About: "Run local models on the Hexagon NPU in Snapdragon chips",
		Builds: map[string]Build{"linux-arm64": {Prefix: "linux-arm64-snapdragon"}, "linux-arm64-bionic": {Prefix: "android-arm64-snapdragon"}}},
}

// Named looks up a backend by config name.
func Named(name string) (Backend, bool) {
	i := slices.IndexFunc(Backends, func(b Backend) bool { return b.Name == strings.ToLower(strings.TrimSpace(name)) })
	if i < 0 {
		return Backend{}, false
	}
	return Backends[i], true
}

// packages.Of looks up a backend by package name.
func Of(name string) (Backend, bool) {
	i := slices.IndexFunc(Backends, func(b Backend) bool { return b.Package == name })
	if i < 0 {
		return Backend{}, false
	}
	return Backends[i], true
}

// Machine captures host target, GPUs, and available system libraries.
type Machine struct {
	// Package manager target triple.
	Target string
	// Detected GPUs, discrete first.
	GPUs []proc.GPU
	// Detected system libraries keyed by Backend.Needs name.
	Libraries map[string]bool
}

// ThisMachine probes the current host target, GPUs, and system libraries.
func ThisMachine() Machine {
	m := Machine{Target: packages.CurrentTarget(), GPUs: proc.ReadGPUs(), Libraries: map[string]bool{}}
	for _, name := range []string{"cuda", "vulkan", "rocm", "levelzero", "opencl"} {
		m.Libraries[name] = Library(name)
	}
	return m
}

// Step represents one candidate backend on the evaluation ladder.
type Step struct {
	Backend Backend
	// Rationale for trying this backend or reason it is excluded.
	Why string
	// True if the backend cannot run on this machine.
	Out bool
}

// Ladder returns candidate backends ordered from best to fallback for choice and m.
func Ladder(choice string, m Machine) []Step {
	choice = strings.ToLower(strings.TrimSpace(choice))
	if choice != "" && choice != Auto {
		backend, ok := Named(choice)
		if !ok {
			return []Step{{Backend: Backend{Name: choice, Title: choice}, Out: true,
				Why: fmt.Sprintf("Unknown backend %q. Choose from %s, or auto.", choice, strings.Join(names(), ", "))}}
		}
		return []Step{m.step(backend, "Selected in settings.")}
	}
	var out []Step
	add := func(name, why string) {
		if slices.ContainsFunc(out, func(s Step) bool { return s.Backend.Name == name }) {
			return
		}
		backend, _ := Named(name)
		out = append(out, m.step(backend, why))
	}
	for _, gpu := range m.GPUs {
		title := gpu.Title()
		switch gpu.Vendor {
		case proc.Apple:
			add("metal", title+" uses Metal.")
		case proc.NVIDIA:
			add("cuda", title+" uses CUDA (fastest).")
			add("cuda12", title+" uses CUDA 12 for older drivers.")
			add("vulkan", title+" also supports Vulkan.")
		case proc.AMD:
			if strings.HasPrefix(m.Target, "darwin") {
				add("metal", title+" uses Metal.")
				continue
			}
			add("vulkan", title+" supports Vulkan.")
			add("hip", title+" supports ROCm when installed.")
		case proc.Intel:
			if strings.HasPrefix(m.Target, "darwin") {
				add("metal", title+" uses Metal.")
				continue
			}
			add("vulkan", title+" supports Vulkan.")
			add("sycl", title+" supports oneAPI when installed.")
			add("sycl-fp32", title+" supports oneAPI in FP32.")
			add("openvino", title+" supports OpenVINO.")
		case proc.Qualcomm:
			add("opencl", title+" supports OpenCL.")
			add("snapdragon", title+" supports the Hexagon NPU.")
			add("vulkan", title+" also supports Vulkan.")
		default:
			add("vulkan", title+" may support Vulkan.")
		}
	}
	why := "Runs all models on the CPU (slower than GPU)."
	if features := proc.CPUFeatures(); len(features) > 0 {
		why = fmt.Sprintf("Runs all models on the CPU with %s (slower than GPU).", strings.Join(features, ", "))
	}
	add("cpu", why)
	return out
}

// names returns all backend identifiers.
func names() []string {
	out := make([]string, len(Backends))
	for i, b := range Backends {
		out[i] = b.Name
	}
	return out
}

// step evaluates whether b can run on m.
func (m Machine) step(b Backend, why string) Step {
	s := Step{Backend: b, Why: why}
	if _, ok := b.Builds[m.Target]; !ok {
		s.Out, s.Why = true, fmt.Sprintf("llama.cpp does not publish a %s build for %s.", b.Title, Words(m.Target))
		return s
	}
	if b.Needs != "" && !m.Libraries[b.Needs] {
		s.Out, s.Why = true, missing(b.Needs)
		return s
	}
	if b.Name == "cuda" || b.Name == "cuda12" {
		want := 13
		if b.Name == "cuda12" {
			want = 12
		}
		for _, gpu := range m.GPUs {
			if gpu.Vendor != proc.NVIDIA || gpu.CUDA == "" {
				continue
			}
			if major := gpu.CUDAMajor(); major < want {
				s.Out, s.Why = true, fmt.Sprintf("Installed NVIDIA driver supports CUDA %s, but this build requires CUDA %d. Update the driver to use it.", gpu.CUDA, want)
			}
			break
		}
	}
	return s
}

// missing returns installation guidance for a missing system library.
func missing(library string) string {
	switch library {
	case "cuda":
		return "NVIDIA driver is not installed, so CUDA is unavailable. Install it from nvidia.com."
	case "vulkan":
		if runtime.GOOS == "windows" {
			return "No Vulkan driver is installed. Install the latest GPU driver from your hardware vendor."
		}
		return "Vulkan loader (libvulkan.so.1) is missing. Install libvulkan1 or vulkan-loader along with your GPU Vulkan driver (such as mesa-vulkan-drivers)."
	case "rocm":
		return "ROCm is not installed. Install it from amd.com, or use Vulkan with your GPU driver."
	case "levelzero":
		return "Intel Level Zero runtime is not installed. Install intel-level-zero-gpu or use Vulkan."
	case "opencl":
		return "No OpenCL driver is installed. Install the Qualcomm GPU driver."
	}
	return "Required system library is missing."
}

// Words formats a target triple into a human-readable platform description.
func Words(target string) string {
	switch target {
	case "win32-x64":
		return "Windows on Intel and AMD processors"
	case "win32-arm64":
		return "Windows on Arm"
	case "linux-x64":
		return "Linux on Intel and AMD processors"
	case "linux-arm64":
		return "Linux on Arm"
	case "linux-x64-musl", "linux-arm64-musl":
		return "musl-based Linux (such as Alpine)"
	case "darwin-x64":
		return "Intel Macs"
	case "darwin-arm64":
		return "Apple silicon Macs"
	}
	if target == packages.Bionic {
		return "Android on Arm"
	}
	if strings.HasSuffix(target, "-bionic") {
		return "Android on this CPU"
	}
	return target
}
