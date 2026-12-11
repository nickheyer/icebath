//go:build linux

package proc

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// gpuScanLimit bounds how many DRM cards and NVIDIA buses are read.
const gpuScanLimit = 16

// wslCUDA is where the WSL GPU bridge mounts the Windows NVIDIA driver's CUDA library, present only when that driver is installed.
const wslCUDA = "/usr/lib/wsl/lib/libcuda.so.1"

// nativeArch returns the process architecture: Linux runs no foreign-architecture userland this process could be emulated in.
func nativeArch(process string) string {
	return process
}

// hostCPU reads the CPU model and vendor from /proc/cpuinfo and the device-tree model.
func hostCPU(string) (string, string) {
	info := readLimited("/proc/cpuinfo", 64<<10)
	return parseCPUInfo(info, readLimited("/proc/device-tree/model", 512)), parseCPUInfoVendor(info)
}

// hostRAM reads MemTotal from /proc/meminfo.
func hostRAM() int64 {
	return parseMeminfoTotal(readLimited("/proc/meminfo", 4096))
}

// gpuClass reads the NVIDIA driver procfs, the WSL GPU bridge, then the PCI vendor IDs of sysfs DRM cards.
func gpuClass(string) string {
	if fileThere("/proc/driver/nvidia/version") || fileThere(wslCUDA) {
		return NVIDIA
	}
	entries, err := os.ReadDir("/sys/class/drm")
	if err != nil {
		return GPUUnknown
	}
	var vendors []string
	for _, entry := range entries[:min(len(entries), gpuScanLimit*4)] {
		name := entry.Name()
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}
		if vendors = append(vendors, read(filepath.Join("/sys/class/drm", name, "device", "vendor"))); len(vendors) == gpuScanLimit {
			break
		}
	}
	return classifyGPUVendors(vendors)
}

// nvidiaGPUList names each NVIDIA GPU from the driver's procfs, with its PCI ID from sysfs.
func nvidiaGPUList() []NvidiaGPU {
	entries, err := os.ReadDir("/proc/driver/nvidia/gpus")
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	slices.Sort(names)
	var out []NvidiaGPU
	for _, bus := range names[:min(len(names), gpuScanLimit)] {
		name := parseNvidiaGPUModel(readLimited(filepath.Join("/proc/driver/nvidia/gpus", bus, "information"), 4096))
		if name == "" {
			continue
		}
		out = append(out, NvidiaGPU{Name: name, PCIID: nvidiaPCIID(read(filepath.Join("/sys/bus/pci/devices", bus, "device")))})
	}
	return out
}

// osRelease returns the kernel release.
func osRelease() string {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return ""
	}
	return unix.ByteSliceToString(name.Release[:])
}

// osLocale reads LANG from the system locale files. The shell's LANG is deliberately not read: it describes a shell, not the account.
func osLocale() string {
	for _, path := range []string{"/etc/locale.conf", "/etc/default/locale"} {
		for line := range strings.Lines(readLimited(path, 16<<10)) {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok || key != "LANG" || value == "" {
				continue
			}
			value, _, _ = strings.Cut(strings.Trim(value, `"'`), ".")
			return strings.ReplaceAll(value, "_", "-")
		}
	}
	return ""
}

// windowsSession reports no session off Windows.
func windowsSession() (uint32, bool) {
	return 0, false
}

// interactive reports whether this process belongs to an audited login session whose user runtime folder exists.
func interactive() bool {
	session := strings.TrimSpace(readLimited("/proc/self/sessionid", 64))
	return session != "" && session != "4294967295" && dirThere("/run/user/"+strconv.Itoa(os.Getuid()))
}

// inWSL reports whether the kernel is the WSL kernel or the WSL interop handler is registered.
func inWSL() bool {
	return strings.Contains(strings.ToLower(readLimited("/proc/sys/kernel/osrelease", 256)), "microsoft") ||
		fileThere("/proc/sys/fs/binfmt_misc/WSLInterop")
}

// readLimited reads at most limit bytes of a small text file, returning "" on error.
func readLimited(path string, limit int64) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	data, _ := io.ReadAll(io.LimitReader(file, limit))
	return strings.TrimPrefix(string(data), "\ufeff")
}

// dirThere reports whether path is a folder.
func dirThere(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
