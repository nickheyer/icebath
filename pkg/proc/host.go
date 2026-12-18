package proc

import (
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// GPU classes reported by Host.GPUClass.
const (
	GPUNone         = "none"
	GPUUnknown      = "unknown"
	GPUAppleSilicon = "apple_silicon"
)

// NVIDIA platforms reported by NvidiaPlatform.
const (
	RTXSpark = "rtx_spark"
	DGXSpark = "dgx_spark"
	Discrete = "discrete"
)

// Host holds OS, architecture, CPU, memory and GPU facts for this machine, read from the registry, sysctl, IOKit, procfs or sysfs
// rather than from the environment, a subprocess or a GPU driver library.
type Host struct {
	// GOOS of this build: linux, darwin or windows.
	OS string
	// Architecture of this process and of the hardware, which differ under emulation: amd64, arm64, x86 or unknown.
	ProcessArch, NativeArch string
	// CPU brand string and vendor, or the core designer on arm64 Linux. Empty when unavailable.
	CPUModel, CPUVendor string
	// Physical memory visible to this OS in bytes, 0 when unavailable.
	RAM int64
	// nvidia, amd, intel, apple_silicon, none, or unknown when display devices were seen but none could be identified.
	GPUClass string
	// NVIDIA GPUs named by the NVIDIA driver or the display adapter list.
	NvidiaGPUs []NvidiaGPU
}

// NvidiaGPU names one NVIDIA GPU.
type NvidiaGPU struct {
	Name string
	// PCI ID with the device above the 16-bit vendor ID, as NVML packs it. 0 when unknown.
	PCIID uint32
}

// host caches the host facts for the process lifetime: hardware does not change under a running process.
var host = sync.OnceValue(func() Host {
	h := Host{OS: runtime.GOOS, ProcessArch: processArch()}
	h.NativeArch = nativeArch(h.ProcessArch)
	h.CPUModel, h.CPUVendor = hostCPU(h.NativeArch)
	h.RAM = hostRAM()
	h.GPUClass = gpuClass(h.NativeArch)
	h.NvidiaGPUs = nvidiaGPUList()
	return h
})

// ReadHost returns the cached host facts.
func ReadHost() Host {
	h := host()
	h.NvidiaGPUs = slices.Clone(h.NvidiaGPUs)
	return h
}

// NormalizeArch returns the canonical architecture name for an OS or Go architecture spelling raw, or unknown.
func NormalizeArch(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "amd64", "x86_64", "x64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	case "x86", "i386", "i686", "386":
		return "x86"
	}
	return "unknown"
}

// processArch returns the architecture this binary was built for.
func processArch() string {
	return NormalizeArch(runtime.GOARCH)
}

// windowsNativeArch returns the architecture that the IsWow64Process2 native IMAGE_FILE_MACHINE value names, or the canonical name
// for machine when native is unknown.
func windowsNativeArch(native uint16, machine string) string {
	switch native {
	case 0x8664:
		return "amd64"
	case 0xAA64:
		return "arm64"
	case 0x014C:
		return "x86"
	}
	return NormalizeArch(machine)
}

// parseCPUInfo returns the first model name or Hardware line of /proc/cpuinfo text, else the device-tree model.
func parseCPUInfo(text, deviceTree string) string {
	for _, key := range []string{"model name", "hardware"} {
		for line := range strings.Lines(text) {
			name, value, ok := strings.Cut(line, ":")
			if ok && strings.HasPrefix(strings.ToLower(name), key) {
				return strings.TrimSpace(value)
			}
		}
	}
	return strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(deviceTree, "\x00", ""), "_", " "))
}

// armImplementer returns the company name of an ARM MIDR implementer code, as arm64 Linux prints it in CPU implementer, or "" for
// an unknown code.
func armImplementer(code uint64) string {
	switch code {
	case 0x41:
		return "ARM"
	case 0x42:
		return "Broadcom"
	case 0x43:
		return "Cavium"
	case 0x46:
		return "Fujitsu"
	case 0x48:
		return "HiSilicon"
	case 0x4E:
		return "NVIDIA"
	case 0x50, 0xC0:
		return "Ampere"
	case 0x51:
		return "Qualcomm"
	case 0x61:
		return "Apple"
	case 0x69:
		return "Intel"
	case 0x6D:
		return "Microsoft"
	}
	return ""
}

// parseCPUInfoVendor returns vendor_id on x86 or the named CPU implementer on arm64 from /proc/cpuinfo text.
func parseCPUInfoVendor(text string) string {
	fields := map[string]string{}
	for line := range strings.Lines(text) {
		if key, value, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	if vendor := fields["vendor_id"]; vendor != "" {
		return vendor
	}
	code, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(fields["CPU implementer"]), "0x"), 16, 32)
	if err != nil {
		return ""
	}
	return armImplementer(code)
}

// parseMeminfoTotal returns MemTotal from /proc/meminfo text in bytes.
func parseMeminfoTotal(text string) int64 {
	for line := range strings.Lines(text) {
		rest, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			if kib, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
				return kib * 1024
			}
		}
	}
	return 0
}

// gpuPriority orders GPU classes so a discrete vendor wins over an integrated one on hybrid machines.
var gpuPriority = []string{NVIDIA, AMD, Intel}

// classifyGPUVendors returns the highest-priority GPU class for PCI vendor IDs, none without a known one, or unknown when devices were
// seen but none of their vendor IDs could be read.
func classifyGPUVendors(ids []string) string {
	if len(ids) > 0 && !slices.ContainsFunc(ids, func(id string) bool { return strings.TrimSpace(id) != "" }) {
		return GPUUnknown
	}
	found := map[string]bool{}
	for _, id := range ids {
		switch vendor := Vendor(id); vendor {
		case NVIDIA, AMD, Intel:
			found[vendor] = true
		}
	}
	for _, class := range gpuPriority {
		if found[class] {
			return class
		}
	}
	return GPUNone
}

// parseNvidiaGPUModel returns the Model value of a /proc/driver/nvidia/gpus/<bus>/information file.
func parseNvidiaGPUModel(information string) string {
	for line := range strings.Lines(information) {
		if model, ok := strings.CutPrefix(line, "Model:"); ok {
			return strings.TrimSpace(model)
		}
	}
	return ""
}

// nvidiaPCIID packs a hex device ID above the NVIDIA vendor ID, or returns 0 when device is not hex.
func nvidiaPCIID(device string) uint32 {
	id, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(device)), "0x"), 16, 16)
	if err != nil {
		return 0
	}
	return uint32(id)<<16 | 0x10de
}

// nvidiaFromAdapters returns the NVIDIA entries of Windows display adapters.
func nvidiaFromAdapters(adapters []GPU) []NvidiaGPU {
	var out []NvidiaGPU
	for _, adapter := range adapters {
		if adapter.Vendor == NVIDIA {
			out = append(out, NvidiaGPU{Name: adapter.Name, PCIID: nvidiaPCIID(adapter.Device)})
		}
	}
	return out
}

// NvidiaN1X reports whether an NVML-packed PCI ID is in NVIDIA's N1X range.
func NvidiaN1X(id uint32) bool {
	return n1x(id)
}

// Markers in CPU, device-tree and GPU names that identify NVIDIA Spark systems.
const rtxSparkMarker = "N1X"

var dgxSparkMarkers = []string{"GB10", "DGX SPARK"}

// ClassifyNvidia returns the NVIDIA platform that the given facts describe, or empty without an NVIDIA GPU.
// rtx_spark is Windows on arm64 whose CPU name carries the N1X marker or whose GPU is in the N1X PCI range. dgx_spark is Linux on arm64
// whose NVIDIA driver names a GB10 GPU or whose CPU or device-tree model names GB10 or DGX Spark. discrete is any other host with an
// NVIDIA GPU.
func ClassifyNvidia(osName, native, cpuModel, gpuClass string, gpus []NvidiaGPU) string {
	cpu := strings.ToUpper(strings.ReplaceAll(cpuModel, "_", " "))
	if native == "arm64" && osName == "windows" {
		if strings.Contains(cpu, rtxSparkMarker) || slices.ContainsFunc(gpus, func(g NvidiaGPU) bool { return g.PCIID != 0 && n1x(g.PCIID) }) {
			return RTXSpark
		}
	}
	if native == "arm64" && osName == "linux" {
		var names strings.Builder
		for _, gpu := range gpus {
			names.WriteString(strings.ToUpper(gpu.Name))
			names.WriteByte(' ')
		}
		for _, marker := range dgxSparkMarkers {
			if strings.Contains(names.String(), marker) || strings.Contains(cpu, marker) {
				return DGXSpark
			}
		}
	}
	if gpuClass == NVIDIA {
		return Discrete
	}
	return ""
}

// NvidiaPlatform returns the NVIDIA platform of this host from cached host facts, or empty without an NVIDIA GPU.
func NvidiaPlatform() string {
	h := host()
	return ClassifyNvidia(h.OS, h.NativeArch, h.CPUModel, h.GPUClass, h.NvidiaGPUs)
}

// MachineKind names the machine as people do: Spark for NVIDIA Spark systems, Mac, PC for Windows, else computer.
func MachineKind(osName, platform string) string {
	switch {
	case platform == RTXSpark || platform == DGXSpark:
		return "Spark"
	case osName == "darwin":
		return "Mac"
	case osName == "windows":
		return "PC"
	}
	return "computer"
}

// HasInterfaceAddress reports whether a network interface currently owns the numeric IP address, not just its network or broadcast.
func HasInterfaceAddress(address string) bool {
	wanted, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	wanted = wanted.WithZone("").Unmap()
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, owned := range addresses {
		prefix, err := netip.ParsePrefix(owned.String())
		if err != nil {
			continue
		}
		if prefix.Addr().WithZone("").Unmap() == wanted {
			return true
		}
	}
	return false
}

// OSRelease returns the OS release as people name it: the macOS version, the Windows major release, or the kernel release.
func OSRelease() string {
	return osRelease()
}

// Locale returns the OS account's first UI language such as de-DE, read from OS settings rather than the environment, or empty.
func Locale() string {
	return osLocale()
}

// WindowsSession returns this process's Windows session ID, or false off Windows or when it cannot be read. Session 0 holds services
// and remote shell logins, never a user's desktop.
func WindowsSession() (uint32, bool) {
	return windowsSession()
}

// Interactive reports whether this process can reach an interactive user session.
func Interactive() bool {
	return interactive()
}

// WSL reports whether this Linux runs inside Windows Subsystem for Linux, read from the kernel rather than the environment.
func WSL() bool {
	return inWSL()
}
