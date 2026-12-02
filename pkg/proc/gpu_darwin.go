//go:build darwin

package proc

import (
	"context"
	"encoding/json"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Graphics processors of this Mac: Apple silicon's, which works in the memory of the whole computer, or on an Intel Mac those System
// Information lists with the memory of their own
func systemGPUs() []GPU {
	if appleSilicon() {
		gpu := GPU{Vendor: Apple, Name: "Apple silicon", Shared: true, Busy: -1}
		if brand, err := unix.Sysctl("machdep.cpu.brand_string"); err == nil && strings.TrimSpace(brand) != "" {
			gpu.Name = strings.TrimSpace(brand)
		}
		if memory, ok := ReadMemory(); ok {
			gpu.Memory, gpu.Free = memory.Total, memory.Available
		}
		return []GPU{gpu}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := Helper(ctx, nil, "/usr/sbin/system_profiler", "SPDisplaysDataType", "-json").Output()
	if err != nil {
		return nil
	}
	var report struct {
		Displays []map[string]any `json:"SPDisplaysDataType"`
	}
	if json.Unmarshal(out, &report) != nil {
		return nil
	}
	var found []GPU
	for _, display := range report.Displays {
		text := func(key string) string { s, _ := display[key].(string); return strings.TrimSpace(s) }
		gpu := GPU{Name: text("sppci_model"), Busy: -1}
		vendor := strings.ToLower(text("spdisplays_vendor"))
		switch {
		case strings.Contains(vendor, "amd") || strings.Contains(vendor, "ati") || strings.Contains(vendor, "1002"):
			gpu.Vendor = AMD
		case strings.Contains(vendor, "intel") || strings.Contains(vendor, "8086"):
			gpu.Vendor = Intel
		case strings.Contains(vendor, "nvidia") || strings.Contains(vendor, "10de"):
			gpu.Vendor = NVIDIA
		}
		if memory := bytesOf(text("spdisplays_vram")); memory > 0 {
			gpu.Memory = memory
		} else if memory := bytesOf(text("spdisplays_vram_shared")); memory > 0 {
			gpu.Memory, gpu.Shared = memory, true
		}
		found = append(found, gpu)
	}
	return found
}

// Whether this Mac runs on Apple silicon, an Intel build of icebath run under Rosetta included
func appleSilicon() bool {
	if runtime.GOARCH == "arm64" {
		return true
	}
	translated, err := unix.SysctlUint32("sysctl.proc_translated")
	return err == nil && translated == 1
}

// Bytes of a size as System Information writes it, such as 4 GB or 1536 MB; 0 when it is no size
func bytesOf(text string) int64 {
	number, unit, _ := strings.Cut(strings.TrimSpace(text), " ")
	n, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0
	}
	switch strings.ToUpper(unit) {
	case "GB":
		return int64(n * (1 << 30))
	case "MB":
		return int64(n * (1 << 20))
	}
	return 0
}
