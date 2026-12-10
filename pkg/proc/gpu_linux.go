//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// systemGPUs enumerates GPUs from /sys/class/drm, reading VRAM, utilization, and kernel driver metadata.
// Devices without dedicated VRAM are treated as shared-memory GPUs.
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
		// WSL exposes no DRM device for the NVIDIA GPU; emit a placeholder for nvidia-smi enrichment.
		found = append(found, GPU{Vendor: NVIDIA, Busy: -1})
	}
	return found
}

// deviceName reads the device product_name or label from sysfs.
func deviceName(device string) string {
	for _, name := range []string{"product_name", "label"} {
		if text := read(filepath.Join(device, name)); text != "" {
			return text
		}
	}
	return ""
}

// read reads and trims a small sysfs/procfs file, returning "" on error.
func read(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// count parses a base-10 integer from a sysfs/procfs file.
func count(path string) (int64, bool) {
	n, err := strconv.ParseInt(read(path), 10, 64)
	return n, err == nil
}

// fileThere reports whether path exists and is a regular file.
func fileThere(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
