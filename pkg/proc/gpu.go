package proc

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Known GPU vendor identifiers.
const (
	NVIDIA   = "nvidia"
	AMD      = "amd"
	Intel    = "intel"
	Apple    = "apple"
	Qualcomm = "qualcomm"
)

// Vendor maps a 4-digit hex PCI vendor ID (with optional 0x prefix) to a known vendor name.
func Vendor(id string) string {
	id = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "0x")
	return map[string]string{"10de": NVIDIA, "1002": AMD, "1022": AMD, "8086": Intel, "106b": Apple, "5143": Qualcomm, "17cb": Qualcomm}[id]
}

// GPU describes a graphics processor detected on the host.
type GPU struct {
	// Vendor constant, or "" if unknown.
	Vendor string
	Name   string
	// Four lowercase hex digits of the PCI device ID, or "" if unknown.
	Device string
	// Total and free memory in bytes (or usable system memory for shared GPUs); 0 if unknown.
	Memory, Free int64
	// True if the GPU shares system RAM rather than using dedicated VRAM.
	Shared bool
	// Driver version and supported CUDA version (for NVIDIA), or "" if unknown.
	Driver, CUDA string
	// Kernel module name (Linux) or driver provider (Windows), or "" if unknown.
	Module string
	// Current GPU utilization percentage, or -1 if unknown.
	Busy int
}

// Title returns a display name for the GPU.
func (g GPU) Title() string {
	if g.Name != "" {
		return g.Name
	}
	switch g.Vendor {
	case NVIDIA:
		return "An NVIDIA graphics processor"
	case AMD:
		return "An AMD graphics processor"
	case Intel:
		return "An Intel graphics processor"
	case Apple:
		return "Apple silicon graphics"
	case Qualcomm:
		return "A Qualcomm Adreno graphics processor"
	}
	return "A graphics processor"
}

// DriverTitle returns the module/provider name and driver version, or "" if both are empty.
func (g GPU) DriverTitle() string {
	return strings.TrimSpace(g.Module + " " + g.Driver)
}

// CUDAMajor returns the major CUDA version supported by the driver, or 0 if unavailable.
func (g GPU) CUDAMajor() int {
	major, _, _ := strings.Cut(g.CUDA, ".")
	n, _ := strconv.Atoi(major)
	return n
}

// Cache duration for GPU readings to avoid running nvidia-smi too frequently.
const gpuFresh = 4 * time.Second

var gpus struct {
	mu   sync.Mutex
	at   time.Time
	read []GPU
}

// ReadGPUs returns detected GPUs sorted with discrete GPUs first and then by memory descending.
// Results are cached briefly and merge OS device discovery with nvidia-smi and CUDA driver data.
func ReadGPUs() []GPU {
	gpus.mu.Lock()
	defer gpus.mu.Unlock()
	if gpus.read != nil && time.Since(gpus.at) < gpuFresh {
		return slices.Clone(gpus.read)
	}
	found := systemGPUs()
	if nvidia := nvidiaGPUs(); len(nvidia) > 0 {
		found = slices.DeleteFunc(found, func(g GPU) bool { return g.Vendor == NVIDIA })
		found = append(nvidia, found...)
	}
	for i := range found {
		if found[i].Vendor == NVIDIA && found[i].CUDA == "" {
			found[i].CUDA = nvidiaCUDA(nvidiaSMI())
		}
	}
	slices.SortStableFunc(found, func(a, b GPU) int {
		if a.Shared != b.Shared {
			if a.Shared {
				return 1
			}
			return -1
		}
		switch {
		case a.Memory > b.Memory:
			return -1
		case a.Memory < b.Memory:
			return 1
		}
		return 0
	})
	if found == nil {
		found = []GPU{}
	}
	gpus.read, gpus.at = found, time.Now()
	return slices.Clone(found)
}

// nvidiaSMI locates the nvidia-smi executable on PATH or standard OS driver locations.
func nvidiaSMI() string {
	if found, err := exec.LookPath("nvidia-smi"); err == nil {
		return found
	}
	var places []string
	switch runtime.GOOS {
	case "windows":
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		programs := os.Getenv("ProgramFiles")
		if programs == "" {
			programs = `C:\Program Files`
		}
		places = []string{filepath.Join(root, "System32", "nvidia-smi.exe"), filepath.Join(programs, "NVIDIA Corporation", "NVSMI", "nvidia-smi.exe")}
	case "linux":
		places = []string{"/usr/lib/wsl/lib/nvidia-smi", "/usr/bin/nvidia-smi"}
	}
	for _, place := range places {
		if info, err := os.Stat(place); err == nil && info.Mode().IsRegular() {
			return place
		}
	}
	return ""
}

// Query fields passed to nvidia-smi.
const nvidiaQuery = "--query-gpu=memory.total,memory.free,name,pci.device_id,memory.used,utilization.gpu,driver_version"

// nvidiaGPUs queries NVIDIA GPUs using nvidia-smi.
func nvidiaGPUs() []GPU {
	smi := nvidiaSMI()
	if smi == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, err := Helper(ctx, nil, smi, nvidiaQuery, "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil
	}
	memory, _ := ReadMemory()
	found := nvidiaRows(out, memory, cudaIntegrated)
	cuda := nvidiaCUDA(smi)
	for i := range found {
		found[i].CUDA, found[i].Module = cuda, "nvidia"
	}
	return found
}

// nvidiaRows parses CSV rows from nvidia-smi using nvidiaQuery column order.
// Shared memory is inferred from N1X PCI IDs or the CUDA integrated attribute when memory is omitted.
func nvidiaRows(out []byte, system Memory, integrated func() (bool, bool)) []GPU {
	reader := csv.NewReader(bytes.NewReader(out))
	reader.FieldsPerRecord, reader.TrimLeadingSpace = -1, true
	var found []GPU
	asked, shared := false, false
	for {
		row, err := reader.Read()
		if err != nil {
			break
		}
		if len(row) < 6 {
			continue
		}
		field := func(i int) string { return strings.TrimSpace(row[i]) }
		mib := func(i int) (int64, bool) {
			n, err := strconv.ParseInt(field(i), 10, 64)
			return n << 20, err == nil && n >= 0
		}
		gpu := GPU{Vendor: NVIDIA, Name: field(2), Busy: -1}
		if busy, err := strconv.Atoi(field(5)); err == nil && busy >= 0 {
			gpu.Busy = busy
		}
		if len(row) > 6 && !unanswered(field(6)) {
			gpu.Driver = field(6)
		}
		total, hasTotal := mib(0)
		free, hasFree := mib(1)
		used, hasUsed := mib(4)
		id, hasID := pciID(field(3))
		if hasID {
			gpu.Device = fmt.Sprintf("%04x", id>>16)
		}
		switch {
		case hasID:
			gpu.Shared = n1x(id)
		case hasTotal:
			if !asked {
				asked = true
				on, ok := integrated()
				shared = ok && on
			}
			gpu.Shared = shared
		default:
			gpu.Shared = true
		}
		switch {
		case hasTotal:
			gpu.Memory = total
			switch {
			case hasFree:
				gpu.Free = min(free, total)
			case hasUsed:
				gpu.Free = max(total-used, 0)
			}
		case gpu.Shared:
			gpu.Memory, gpu.Free = system.Total, system.Available
		}
		found = append(found, gpu)
	}
	return found
}

// unanswered reports whether an nvidia-smi field represents a missing or unsupported value.
func unanswered(text string) bool {
	text = strings.Trim(strings.TrimSpace(text), "[]")
	return text == "" || strings.EqualFold(text, "N/A") || strings.EqualFold(text, "Not Supported")
}

// pciID parses an nvidia-smi 32-bit hex PCI ID (device in upper 16 bits, vendor in lower 16 bits).
func pciID(text string) (uint32, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	digits, ok := strings.CutPrefix(text, "0x")
	if !ok || digits == "" || len(digits) > 8 {
		return 0, false
	}
	n, err := strconv.ParseUint(digits, 16, 32)
	return uint32(n), err == nil
}

// n1x reports whether a PCI ID belongs to NVIDIA's N1X unified-memory range.
func n1x(id uint32) bool {
	device := id >> 16
	return id&0xffff == 0x10de && device >= 0x2e00 && device <= 0x2e3f
}

// Matches the CUDA version header line in nvidia-smi output.
var cudaLine = regexp.MustCompile(`CUDA Version:\s*([0-9]+(?:\.[0-9]+)*)`)

var cudaRead struct {
	mu      sync.Mutex
	at      time.Time
	version string
}

// nvidiaCUDA returns the supported CUDA version from nvidia-smi or the CUDA driver API, cached for 5 minutes.
func nvidiaCUDA(smi string) string {
	cudaRead.mu.Lock()
	defer cudaRead.mu.Unlock()
	if !cudaRead.at.IsZero() && time.Since(cudaRead.at) < 5*time.Minute {
		return cudaRead.version
	}
	cudaRead.at = time.Now()
	cudaRead.version = ""
	if smi != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		out, err := Helper(ctx, nil, smi).Output()
		if m := cudaLine.FindSubmatch(out); err == nil && m != nil {
			cudaRead.version = string(m[1])
		}
	}
	if cudaRead.version == "" {
		cudaRead.version, _ = cudaDriver()
	}
	return cudaRead.version
}

// Matches dotted NVIDIA driver version numbers such as 580.65.06.
var driverVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)+$`)

// nvidiaModuleVersion extracts the driver version from /proc/driver/nvidia/version output.
func nvidiaModuleVersion(text string) string {
	for line := range strings.Lines(text) {
		_, after, ok := strings.Cut(line, "NVRM version:")
		if !ok {
			continue
		}
		if _, module, ok := strings.Cut(after, "Kernel Module"); ok {
			after = module
		}
		for _, word := range strings.Fields(after) {
			if driverVersion.MatchString(word) {
				return word
			}
		}
	}
	return ""
}

// CU_DEVICE_ATTRIBUTE_INTEGRATED from the CUDA driver API.
const cudaAttributeIntegrated = 18

// cudaOf formats a CUDA driver version integer (e.g., 13000 -> "13.0").
func cudaOf(code int) (string, bool) {
	if code <= 0 {
		return "", false
	}
	return strconv.Itoa(code/1000) + "." + strconv.Itoa(code%1000/10), true
}

// displayRow stores Windows registry Display class values for one adapter.
type displayRow struct {
	Key, Matching, Description, Version, Provider string
}

// displayAdapters converts Windows registry display rows into GPU entries, filtering out non-PCI virtual adapters.
func displayAdapters(rows []displayRow) []GPU {
	var out []GPU
	for _, row := range rows {
		upper := strings.ToUpper(row.Matching)
		gpu := GPU{Name: strings.TrimSpace(row.Description), Driver: strings.TrimSpace(row.Version), Module: strings.TrimSpace(row.Provider),
			Busy: -1}
		switch {
		case strings.Contains(upper, "VEN_"):
			gpu.Vendor, gpu.Device = Vendor(hexAfter(upper, "VEN_")), strings.ToLower(hexAfter(upper, "DEV_"))
		case row.Matching == "" && digits(row.Key):
		default:
			continue
		}
		out = append(out, gpu)
	}
	return out
}

// hexAfter returns up to four characters immediately following tag in text.
func hexAfter(text, tag string) string {
	_, rest, ok := strings.Cut(text, tag)
	if !ok {
		return ""
	}
	return rest[:min(len(rest), 4)]
}

// digits reports whether text consists solely of one or more ASCII digits.
func digits(text string) bool {
	return text != "" && strings.Trim(text, "0123456789") == ""
}
