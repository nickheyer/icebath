//go:build darwin

package proc

import (
	"strings"

	"golang.org/x/sys/unix"
)

// systemGPUs returns the Apple silicon unified GPU, or the PCI display controllers that IOKit lists on Intel Macs.
func systemGPUs() []GPU {
	memory, measured := ReadMemory()
	if appleSilicon() {
		gpu := GPU{Vendor: Apple, Name: "Apple silicon", Shared: true, Busy: -1}
		if brand, err := unix.Sysctl("machdep.cpu.brand_string"); err == nil && strings.TrimSpace(brand) != "" {
			gpu.Name = strings.TrimSpace(brand)
		}
		if measured {
			gpu.Memory, gpu.Free = memory.Total, memory.Available
		}
		return []GPU{gpu}
	}
	devices, _ := pciDisplays()
	var found []GPU
	for _, device := range devices {
		gpu := GPU{Vendor: Vendor(device.vendor), Device: device.device, Name: device.model, Busy: -1}
		switch {
		case device.vram > 0:
			gpu.Memory = device.vram
		case measured:
			gpu.Shared, gpu.Memory, gpu.Free = true, memory.Total, memory.Available
		default:
			gpu.Shared = true
		}
		found = append(found, gpu)
	}
	return found
}

// appleSilicon reports whether the host is Apple silicon, including under Rosetta translation.
func appleSilicon() bool {
	return nativeArch(processArch()) == "arm64"
}
