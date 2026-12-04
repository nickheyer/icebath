//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Graphics processors the kernel's DRM devices name: the maker and the PCI device of each, the memory of its own amdgpu counts, a name
// where the device gives one, the kernel's module that drives it with that module's version, NVIDIA's from the version its driver writes.
// One with no memory of its own counted is taken as working in the computer's memory, as integrated processors do
func systemGPUs() []GPU {
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*")
	slices.Sort(cards)
	seen := map[string]bool{}
	var found []GPU
	for _, card := range cards {
		if strings.Contains(filepath.Base(card), "-") {
			continue
		}
		device := filepath.Join(card, "device")
		real, err := filepath.EvalSymlinks(device)
		if err != nil || seen[real] {
			continue
		}
		seen[real] = true
		vendor := Vendor(read(filepath.Join(device, "vendor")))
		if vendor == "" {
			continue
		}
		gpu := GPU{Vendor: vendor, Name: deviceName(device), Busy: -1}
		if id := strings.TrimPrefix(strings.ToLower(read(filepath.Join(device, "device"))), "0x"); len(id) == 4 {
			gpu.Device = id
		}
		if driver, err := filepath.EvalSymlinks(filepath.Join(device, "driver")); err == nil {
			gpu.Module = filepath.Base(driver)
			gpu.Driver = read(filepath.Join("/sys/module", gpu.Module, "version"))
			if gpu.Module == "nvidia" {
				gpu.Driver = nvidiaModuleVersion(read("/proc/driver/nvidia/version"))
			}
		}
		total, okTotal := count(filepath.Join(device, "mem_info_vram_total"))
		used, okUsed := count(filepath.Join(device, "mem_info_vram_used"))
		if busy, ok := count(filepath.Join(device, "gpu_busy_percent")); ok {
			gpu.Busy = int(busy)
		}
		switch {
		case okTotal && total > 512<<20:
			gpu.Memory = total
			if okUsed {
				gpu.Free = max(total-used, 0)
			}
		default:
			gpu.Shared = true
			if memory, ok := ReadMemory(); ok {
				gpu.Memory, gpu.Free = memory.Total, memory.Available
			}
		}
		found = append(found, gpu)
	}
	if len(found) == 0 && fileThere("/usr/lib/wsl/lib/libcuda.so.1") {
		// WSL shows no DRM device of the NVIDIA processor its driver serves, which nvidia-smi reads instead
		found = append(found, GPU{Vendor: NVIDIA, Busy: -1})
	}
	return found
}

// Name the device's own files give it, empty when none does
func deviceName(device string) string {
	for _, name := range []string{"product_name", "label"} {
		if text := read(filepath.Join(device, name)); text != "" {
			return text
		}
	}
	return ""
}

// Text of a small file of the kernel, trimmed. Empty when it can't be read
func read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Whole number a file of the kernel holds. false when it can't be read
func count(path string) (int64, bool) {
	n, err := strconv.ParseInt(read(path), 10, 64)
	return n, err == nil
}

// Whether a regular file is at the path
func fileThere(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
