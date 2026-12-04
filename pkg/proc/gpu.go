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

// Makers of graphics processors, as the PCI ids of their devices name them
const (
	NVIDIA   = "nvidia"
	AMD      = "amd"
	Intel    = "intel"
	Apple    = "apple"
	Qualcomm = "qualcomm"
)

// Maker of a device by its PCI vendor id, as four hex digits with or without 0x. Empty for one of another maker
func Vendor(id string) string {
	id = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(id)), "0x")
	return map[string]string{"10de": NVIDIA, "1002": AMD, "1022": AMD, "8086": Intel, "106b": Apple, "5143": Qualcomm, "17cb": Qualcomm}[id]
}

// One graphics processor of this computer as its system and driver tell it
type GPU struct {
	// One of the makers above, empty when it is not known
	Vendor string
	Name   string
	// Its PCI device id as four lower case hex digits, empty when the system does not say
	Device string
	// Memory of its own in bytes and how much of it is free now, both zero when the system does not say. For one that shares the computer's
	// memory, what of that memory it may use
	Memory, Free int64
	// It works in the computer's memory rather than memory of its own, as an integrated, an Apple silicon or an NVIDIA N1X processor does
	Shared bool
	// Version of its driver, and for an NVIDIA one the newest CUDA its driver runs, such as 13.0; empty when not known
	Driver, CUDA string
	// The driver by name: the kernel's module on Linux, such as amdgpu, or the maker of the driver on Windows. Empty when not known
	Module string
	// Share of the last moment it was busy, in percent, -1 when not known
	Busy int
}

// Name of the GPU as a user reads it: its own, otherwise its maker's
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

// The driver as a user reads it, its name before its version, such as nvidia 580.65.06; empty when neither is known
func (g GPU) DriverTitle() string {
	return strings.TrimSpace(g.Module + " " + g.Driver)
}

// Major version of the CUDA the driver runs, 0 when it runs none or is not known
func (g GPU) CUDAMajor() int {
	major, _, _ := strings.Cut(g.CUDA, ".")
	n, _ := strconv.Atoi(major)
	return n
}

// How long a reading of the GPUs is kept before they are asked again, as asking runs nvidia-smi
const gpuFresh = 4 * time.Second

var gpus struct {
	mu   sync.Mutex
	at   time.Time
	read []GPU
}

// Graphics processors of this computer, discrete ones first and then by their memory, as read within the last few seconds: each from the
// system's own record of its devices, an NVIDIA one from its driver's nvidia-smi, which tells its free memory and the CUDA it runs, and
// the CUDA of the driver itself where nvidia-smi is not there to say. Empty when the computer has none or the system tells nothing of them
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

// The nvidia-smi of this computer: on PATH, otherwise where the driver puts it on Windows or in WSL. Empty when the computer has none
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

// What nvidia-smi is asked of each processor: alpha's six fields, then the version of the driver
const nvidiaQuery = "--query-gpu=memory.total,memory.free,name,pci.device_id,memory.used,utilization.gpu,driver_version"

// What the driver of the NVIDIA processors says of them, empty when there is no driver or it does not answer within a few seconds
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

// The processors of nvidia-smi's rows, one each, in the order of nvidiaQuery, a name with a comma quoted: the memory and how much is free in
// MiB, the name, the PCI id with the device above the vendor, the memory used, how busy it is and the driver's version after them where
// given. One of NVIDIA's N1X range, or whose memory nvidia-smi does not count, works in the computer's memory, of which it gets what the
// system has. One whose PCI id is not told is judged by the CUDA driver's integrated attribute, asked once at most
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

// Whether a field of nvidia-smi is one it could not answer, as N/A or [Not Supported]
func unanswered(text string) bool {
	text = strings.Trim(strings.TrimSpace(text), "[]")
	return text == "" || strings.EqualFold(text, "N/A") || strings.EqualFold(text, "Not Supported")
}

// A PCI id as nvidia-smi writes it, 0x and eight hex digits with the device above the vendor. false for one that is not told or is no id
func pciID(text string) (uint32, bool) {
	text = strings.ToLower(strings.TrimSpace(text))
	digits, ok := strings.CutPrefix(text, "0x")
	if !ok || digits == "" || len(digits) > 8 {
		return 0, false
	}
	n, err := strconv.ParseUint(digits, 16, 32)
	return uint32(n), err == nil
}

// Whether a PCI id is one of NVIDIA's N1X range, processors that work in the computer's memory, as alpha's products.go knows them
func n1x(id uint32) bool {
	device := id >> 16
	return id&0xffff == 0x10de && device >= 0x2e00 && device <= 0x2e3f
}

// Version line of the CUDA the driver runs, as nvidia-smi heads its report with it
var cudaLine = regexp.MustCompile(`CUDA Version:\s*([0-9]+(?:\.[0-9]+)*)`)

var cudaRead struct {
	mu      sync.Mutex
	at      time.Time
	version string
}

// Newest CUDA the NVIDIA driver runs, as nvidia-smi's report says it, otherwise as the driver's own cuDriverGetVersion does, read once
// every few minutes as the driver changes only when it is installed again. Empty when neither says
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

// A version as NVIDIA numbers its drivers, numbers joined by dots such as 580.65.06
var driverVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)+$`)

// Version of NVIDIA's kernel module as /proc/driver/nvidia/version tells it, such as 580.65.06: the first version among the words after
// "Kernel Module" on its "NVRM version:" line, which NVIDIA's README shows as "NVIDIA UNIX x86_64 Kernel Module  [...]" or, for the open
// flavor, "NVIDIA UNIX Open Kernel Module for x86_64  [...]", otherwise the first after "NVRM version:". Empty when the line holds none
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

// The attribute of a CUDA device that says it works in the computer's memory, as the CUDA driver API numbers it (alpha's)
const cudaAttributeIntegrated = 18

// A version of CUDA as cuDriverGetVersion gives it, 1000 times the major and 10 times the minor, such as 13000 for 13.0; false for none
func cudaOf(code int) (string, bool) {
	if code <= 0 {
		return "", false
	}
	return strconv.Itoa(code/1000) + "." + strconv.Itoa(code%1000/10), true
}

// One adapter of the display class of the Windows registry: the name of its subkey, its MatchingDeviceId, DriverDesc, DriverVersion and
// ProviderName
type displayRow struct {
	Key, Matching, Description, Version, Provider string
}

// Graphics processors of the display class rows, as alpha parses them: one whose matching id names a PCI vendor with its maker and
// device, one of a numbered subkey with no matching id kept with neither, any other left out, as the remote and virtual adapters are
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

// Four hex characters after a tag in a device id, fewer where the id ends, empty when the tag is not there
func hexAfter(text, tag string) string {
	_, rest, ok := strings.Cut(text, tag)
	if !ok {
		return ""
	}
	return rest[:min(len(rest), 4)]
}

// Whether the text is one or more ASCII digits
func digits(text string) bool {
	return text != "" && strings.Trim(text, "0123456789") == ""
}
