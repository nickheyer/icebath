package packages

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Choice of the backend that picks the best one this computer runs
const Auto = "auto"

// One build of llama.cpp for a target: its release file is llama-b<build>-bin-<Prefix><Toolkit><Suffix>, the toolkit being the version of
// the GPU platform it was built against where its name carries one, such as CUDA's 13.4
type Build struct {
	Prefix, Toolkit, Suffix string
	// A runtime archive of the toolkit goes beside it, as CUDA's cudart does
	Runtime bool
}

// Name the build has among the files of a release, between the build number and the extension, with the toolkit given
func (b Build) infix(toolkit string) string {
	return b.Prefix + toolkit + b.Suffix
}

// One build of llama.cpp for a kind of hardware, the package it installs as and the targets llama.cpp publishes it for
type Backend struct {
	// Word the settings and commands name it by, and its package
	Name, Package string
	// What a user calls it, and what it runs models on
	Title, About string
	// It runs models on a graphics processor, so a start that finds none is a start that failed
	GPU bool
	// Builds by target
	Builds map[string]Build
	// System library it loads that the computer must have, by the name Library looks for. Empty for none
	Needs string
}

// Every backend, the order in which the package manager lists them
var Backends = []Backend{
	{Name: "cpu", Package: "llamacpp-cpu", Title: "CPU", About: "Runs local models on the processor, which every computer can", Builds: map[string]Build{
		"darwin-arm64": {Prefix: "macos-arm64"}, "darwin-x64": {Prefix: "macos-x64"}, "linux-arm64": {Prefix: "ubuntu-arm64"},
		"linux-arm64-bionic": {Prefix: "android-arm64"}, "linux-x64": {Prefix: "ubuntu-x64"}, "win32-arm64": {Prefix: "win-cpu-arm64"},
		"win32-x64": {Prefix: "win-cpu-x64"}}},
	{Name: "cuda", Package: "llamacpp-cuda", Title: "CUDA 13", About: "Runs local models on NVIDIA graphics with a driver for CUDA 13", GPU: true,
		Needs: "cuda", Builds: map[string]Build{
			"linux-arm64": {Prefix: "ubuntu-cuda-", Toolkit: "13.4", Suffix: "-arm64", Runtime: true},
			"linux-x64":   {Prefix: "ubuntu-cuda-", Toolkit: "13.4", Suffix: "-x64", Runtime: true},
			"win32-arm64": {Prefix: "win-cuda-", Toolkit: "13.4", Suffix: "-arm64", Runtime: true},
			"win32-x64":   {Prefix: "win-cuda-", Toolkit: "13.4", Suffix: "-x64", Runtime: true}}},
	{Name: "cuda12", Package: "llamacpp-cuda12", Title: "CUDA 12", About: "Runs local models on NVIDIA graphics whose driver runs CUDA 12",
		GPU: true, Needs: "cuda", Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-cuda-", Toolkit: "12.8", Suffix: "-x64", Runtime: true},
			"win32-x64": {Prefix: "win-cuda-", Toolkit: "12.4", Suffix: "-x64", Runtime: true}}},
	{Name: "vulkan", Package: "llamacpp-vulkan", Title: "Vulkan", About: "Runs local models on any graphics with a Vulkan driver", GPU: true,
		Needs: "vulkan", Builds: map[string]Build{
			"linux-arm64": {Prefix: "ubuntu-vulkan-arm64"}, "linux-x64": {Prefix: "ubuntu-vulkan-x64"},
			"win32-arm64": {Prefix: "win-vulkan-arm64"}, "win32-x64": {Prefix: "win-vulkan-x64"}}},
	{Name: "hip", Package: "llamacpp-hip", Title: "ROCm", About: "Runs local models on AMD graphics through ROCm", GPU: true, Needs: "rocm",
		Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-rocm-", Toolkit: "10.0", Suffix: "-x64"},
			"win32-x64": {Prefix: "win-rocm-", Toolkit: "10.0", Suffix: "-x64"}}},
	{Name: "metal", Package: "llamacpp-metal", Title: "Metal", About: "Runs local models on the graphics of a Mac", GPU: true, Builds: map[string]Build{
		"darwin-arm64": {Prefix: "macos-arm64"}, "darwin-x64": {Prefix: "macos-x64"}}},
	{Name: "sycl", Package: "llamacpp-sycl", Title: "SYCL", About: "Runs local models on Intel graphics through oneAPI", GPU: true,
		Needs: "levelzero", Builds: map[string]Build{"linux-x64": {Prefix: "ubuntu-sycl-fp16-x64"}, "win32-x64": {Prefix: "win-sycl-x64"}}},
	{Name: "sycl-fp32", Package: "llamacpp-sycl-fp32", Title: "SYCL FP32",
		About: "Runs local models on Intel graphics through oneAPI in full precision", GPU: true, Needs: "levelzero",
		Builds: map[string]Build{"linux-x64": {Prefix: "ubuntu-sycl-fp32-x64"}}},
	{Name: "openvino", Package: "llamacpp-openvino", Title: "OpenVINO", About: "Runs local models on Intel processors, graphics and NPUs",
		Builds: map[string]Build{
			"linux-x64": {Prefix: "ubuntu-openvino-", Toolkit: "2026.4.1", Suffix: "-x64"},
			"win32-x64": {Prefix: "win-openvino-", Toolkit: "2026.4.1", Suffix: "-x64"}}},
	{Name: "opencl", Package: "llamacpp-opencl", Title: "Adreno", About: "Runs local models on the Adreno graphics of Snapdragon laptops",
		GPU: true, Needs: "opencl", Builds: map[string]Build{"win32-arm64": {Prefix: "win-opencl-adreno-arm64"}}},
	{Name: "snapdragon", Package: "llamacpp-snapdragon", Title: "Snapdragon", About: "Runs local models on the Hexagon processor of Snapdragon chips",
		Builds: map[string]Build{"linux-arm64": {Prefix: "linux-arm64-snapdragon"}, "linux-arm64-bionic": {Prefix: "android-arm64-snapdragon"}}},
}

// Backend of the word the settings name it by, false for a word that names none
func Named(name string) (Backend, bool) {
	i := slices.IndexFunc(Backends, func(b Backend) bool { return b.Name == strings.ToLower(strings.TrimSpace(name)) })
	if i < 0 {
		return Backend{}, false
	}
	return Backends[i], true
}

// Backend a package installs, false for a package of no backend
func Of(name string) (Backend, bool) {
	i := slices.IndexFunc(Backends, func(b Backend) bool { return b.Package == name })
	if i < 0 {
		return Backend{}, false
	}
	return Backends[i], true
}

// What of a computer decides the backends it tries
type Machine struct {
	// Target of the package manager it installs for
	Target string
	// Graphics processors, discrete ones first
	GPUs []proc.GPU
	// System libraries the backends load, by the name Library looks for, and whether the computer has each
	Libraries map[string]bool
}

// This computer as the backends see it
func ThisMachine() Machine {
	m := Machine{Target: packages.CurrentTarget(), GPUs: proc.ReadGPUs(), Libraries: map[string]bool{}}
	for _, name := range []string{"cuda", "vulkan", "rocm", "levelzero", "opencl"} {
		m.Libraries[name] = Library(name)
	}
	return m
}

// One backend a computer tries, in the order it tries them, and why it stands there
type Step struct {
	Backend Backend
	// Why the computer tries it, or why it can't run there, a sentence
	Why string
	// It can't run there: llama.cpp builds none for it, or what it needs is missing
	Out bool
}

// Backends the computer tries for the choice of the settings, best first, the first that is not out being the one it runs: by name, the
// backend alone; auto, those its graphics processors are served by, then the processor's own
func Ladder(choice string, m Machine) []Step {
	choice = strings.ToLower(strings.TrimSpace(choice))
	if choice != "" && choice != Auto {
		backend, ok := Named(choice)
		if !ok {
			return []Step{{Backend: Backend{Name: choice, Title: choice}, Out: true,
				Why: fmt.Sprintf("There is no backend named %s. Pick one of %s, or auto.", choice, strings.Join(names(), ", "))}}
		}
		return []Step{m.step(backend, "It is the one the settings name.")}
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
			add("metal", title+" runs models with Metal.")
		case proc.NVIDIA:
			add("cuda", title+" runs models fastest with CUDA.")
			add("cuda12", title+" runs models with CUDA 12 where its driver is older.")
			add("vulkan", title+" runs models with Vulkan too.")
		case proc.AMD:
			if strings.HasPrefix(m.Target, "darwin") {
				add("metal", title+" runs models with Metal.")
				continue
			}
			add("vulkan", title+" runs models with Vulkan.")
			add("hip", title+" runs models with ROCm where it is installed.")
		case proc.Intel:
			if strings.HasPrefix(m.Target, "darwin") {
				add("metal", title+" runs models with Metal.")
				continue
			}
			add("vulkan", title+" runs models with Vulkan.")
			add("sycl", title+" runs models with oneAPI where its runtime is installed.")
			add("sycl-fp32", title+" runs models with oneAPI in full precision.")
			add("openvino", title+" runs models with OpenVINO.")
		case proc.Qualcomm:
			add("opencl", title+" runs models with OpenCL.")
			add("snapdragon", title+" runs models on the Hexagon processor beside it.")
			add("vulkan", title+" runs models with Vulkan too.")
		default:
			add("vulkan", title+" may run models with Vulkan.")
		}
	}
	why := "The processor runs every model, more slowly than graphics."
	if features := proc.CPUFeatures(); len(features) > 0 {
		why = fmt.Sprintf("The processor runs every model, more slowly than graphics, with its %s instructions.", strings.Join(features, ", "))
	}
	add("cpu", why)
	return out
}

// Backends by the words they are named by
func names() []string {
	out := make([]string, len(Backends))
	for i, b := range Backends {
		out[i] = b.Name
	}
	return out
}

// The backend as a step of the computer's ladder: out when llama.cpp builds none for the computer, its driver is too old or a library it
// loads is missing
func (m Machine) step(b Backend, why string) Step {
	s := Step{Backend: b, Why: why}
	if _, ok := b.Builds[m.Target]; !ok {
		s.Out, s.Why = true, fmt.Sprintf("llama.cpp does not publish the %s build for %s.", b.Title, Words(m.Target))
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
				s.Out, s.Why = true, fmt.Sprintf("The NVIDIA driver here runs CUDA %s, and this build needs CUDA %d. A newer driver runs it.", gpu.CUDA, want)
			}
			break
		}
	}
	return s
}

// What a missing system library keeps from running, and what puts it there
func missing(library string) string {
	switch library {
	case "cuda":
		return "The NVIDIA driver is not installed, so there is no CUDA to run on. Install the driver from nvidia.com."
	case "vulkan":
		if runtime.GOOS == "windows" {
			return "No Vulkan driver is installed. The graphics driver of the processor's maker brings one."
		}
		return "The Vulkan loader, libvulkan.so.1, is not installed. Install the package of your system that has it, such as libvulkan1 " +
			"or vulkan-loader, with the Vulkan driver of your graphics, such as mesa-vulkan-drivers."
	case "rocm":
		return "ROCm is not installed. Install it from amd.com, or use Vulkan, which needs no more than the graphics driver."
	case "levelzero":
		return "Intel's Level Zero runtime is not installed. Install the compute runtime of Intel graphics, such as intel-level-zero-gpu, or use " +
			"Vulkan."
	case "opencl":
		return "No OpenCL driver is installed. The Qualcomm graphics driver brings one."
	}
	return "A library it needs is missing."
}

// A target as a user reads it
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
		return "Linux systems built on musl, such as Alpine"
	case "darwin-x64":
		return "Intel Macs"
	case "darwin-arm64":
		return "Macs with Apple silicon"
	}
	if target == packages.Bionic {
		return "Android on Arm"
	}
	if strings.HasSuffix(target, "-bionic") {
		return "Android on this processor"
	}
	return target
}
