package engine

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// Minimum GPU memory reserved for other programs, and the fraction reserved on larger cards.
	marginFloor = int64(2) << 30
	marginShare = 0.09
	// Fraction of unified memory reserved for the system and other programs.
	sharedHeadroom = 0.20
	// Minimum GPU memory left free alongside memory already used by other programs at launch.
	launchHeadroom = int64(1) << 30
	// Cache TTL for listed devices, since probing them spawns the binary.
	devicesFresh = time.Minute
)

// Device represents a compute device reported by llama-server --list-devices.
type Device struct {
	Name, Description string
	Memory, Free      int64
}

// deviceLine parses one line of llama-server --list-devices output (name, description, total MiB, free MiB), compiled on first use.
var deviceLine = lazyRegexp(`^\s*([A-Za-z0-9_]+):\s*(.*?)\s*\((\d+)\s*MiB,\s*(\d+)\s*MiB free\)\s*$`)

var listed struct {
	mu   sync.Mutex
	read map[string]listing
}

type listing struct {
	at      time.Time
	devices []Device
	err     error
}

// Devices runs binary --list-devices in its own directory with bundled libraries first and caches the result for one minute.
func Devices(binary string) ([]Device, error) {
	listed.mu.Lock()
	if listed.read == nil {
		listed.read = map[string]listing{}
	}
	if held, ok := listed.read[binary]; ok && time.Since(held.at) < devicesFresh {
		listed.mu.Unlock()
		return held.devices, held.err
	}
	listed.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--list-devices")
	cmd.Dir = filepath.Dir(binary)
	cmd.Env = proc.Environ(llamacpppackages.Environment(filepath.Dir(binary), proc.Machine()))
	proc.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	var devices []Device
	lines := deviceLine()
	for _, line := range splitLines(string(out)) {
		m := lines.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		memory, _ := strconv.ParseInt(m[3], 10, 64)
		free, _ := strconv.ParseInt(m[4], 10, 64)
		devices = append(devices, Device{Name: m[1], Description: m[2], Memory: memory << 20, Free: free << 20})
	}
	if err != nil && len(devices) == 0 {
		err = said(err, out)
	} else {
		err = nil
	}
	listed.mu.Lock()
	listed.read[binary] = listing{at: time.Now(), devices: devices, err: err}
	listed.mu.Unlock()
	return devices, err
}

// margin returns the memory reserved for other programs from pool: the configured reserve or max(marginFloor, pool*marginShare).
func (e *Engine) margin(pool int64) int64 {
	if reserve := int64(e.config.GetInt(llamacppconfig.Reserve)); reserve > 0 {
		return reserve
	}
	return max(marginFloor, int64(float64(pool)*marginShare))
}

// Budget returns the memory budget for models. When planning is true, it uses total memory for download sizing; otherwise it uses
// currently available memory. Systems without a GPU or using the CPU backend use shared system memory.
func (e *Engine) Budget(planning bool) Budget {
	memory, _ := proc.ReadMemory()
	backend, binary := e.serving()
	if backend == "cpu" {
		return e.sharedBudget(memory.Total, memory.Available, planning, "")
	}
	if binary != "" {
		if devices, err := Devices(binary); err == nil && len(devices) > 0 {
			d := devices[0]
			usable := d.Free
			if planning {
				usable = d.Memory
			}
			ram := memory.Available
			if planning {
				ram = memory.Total
			}
			if gpu := e.firstGPU(); gpu.Shared || runtime.GOOS == "darwin" {
				return e.sharedBudget(memory.Total, memory.Available, planning, d.Description)
			}
			return Budget{Usable: max(0, usable-e.margin(d.Memory)), Device: d.Memory, RAM: ram, GPU: d.Description, Lazy: e.lazyReads()}
		}
	}
	gpu := e.firstGPU()
	switch {
	case gpu.Vendor == "":
		return e.sharedBudget(memory.Total, memory.Available, planning, "")
	case gpu.Shared:
		return e.sharedBudget(memory.Total, memory.Available, planning, gpu.Title())
	}
	usable, ram := gpu.Free, memory.Available
	if planning {
		usable, ram = gpu.Memory, memory.Total
	}
	return Budget{Usable: max(0, usable-e.margin(gpu.Memory)), Device: gpu.Memory, RAM: ram, GPU: gpu.Title(), Lazy: e.lazyReads()}
}

// sharedBudget computes a budget backed by system RAM (Apple silicon, integrated GPUs, or CPU-only). On Windows, available commit charge
// caps usable memory.
func (e *Engine) sharedBudget(total, available int64, planning bool, gpu string) Budget {
	base := total
	if !planning {
		base = min(total, available)
	}
	usable := int64(float64(base) * (1 - sharedHeadroom))
	if reserve := int64(e.config.GetInt(llamacppconfig.Reserve)); reserve > 0 {
		usable = max(0, base-reserve)
	}
	b := Budget{Usable: usable, Device: total, Shared: true, GPU: gpu, Lazy: gpu != "" && e.lazyReads()}
	if room, ok := commitRoom(); ok && !planning {
		b.Commit = &room
		b.Usable = min(b.Usable, int64(float64(room)*(1-sharedHeadroom)))
	}
	return b
}

// firstGPU returns the primary GPU (discrete preferred), or a zero value if none is present.
func (e *Engine) firstGPU() proc.GPU {
	if gpus := proc.ReadGPUs(); len(gpus) > 0 {
		return gpus[0]
	}
	return proc.GPU{}
}

// launchBudget caps capacity.Usable against currently free memory, crediting back own bytes already used by the model.
func (e *Engine) launchBudget(capacity Budget, own int64) Budget {
	live := capacity
	if capacity.Shared {
		now := e.Budget(false)
		live.Usable = min(capacity.Usable, now.Usable+own)
		live.Commit = now.Commit
		return live
	}
	now := e.Budget(false)
	others := max(0, capacity.Device-(now.Usable+e.margin(capacity.Device))-own)
	live.Usable = min(capacity.Usable, max(0, capacity.Device-others-launchHeadroom))
	return live
}
