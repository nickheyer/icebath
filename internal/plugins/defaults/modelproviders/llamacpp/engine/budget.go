package engine

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

const (
	// Least of the graphics' memory left to other programs, and the share of it left on a larger card
	marginFloor = int64(2) << 30
	marginShare = 0.09
	// Share of shared memory the models leave to the system and its programs
	sharedHeadroom = 0.20
	// Bytes left free beside the memory other programs hold now, as a launch plans against what is free
	launchHeadroom = int64(1) << 30
	// How long the devices an engine lists are kept, as listing them starts its server
	devicesFresh = time.Minute
)

// One device an engine lists: its name such as CUDA0, what it is, and its memory and what of it is free
type Device struct {
	Name, Description string
	Memory, Free      int64
}

// A line of llama-server --list-devices: name, description, memory and free memory in MiB
var deviceLine = regexp.MustCompile(`^\s*([A-Za-z0-9_]+):\s*(.*?)\s*\((\d+)\s*MiB,\s*(\d+)\s*MiB free\)\s*$`)

var listed struct {
	mu   sync.Mutex
	read map[string]listing
}

type listing struct {
	at      time.Time
	devices []Device
	err     error
}

// What the engine of the binary runs models on, as its --list-devices says, read in its own folder with its libraries first. Kept a
// minute for each binary. An error says why it could not list any, its own words where it said them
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
	for _, line := range splitLines(string(out)) {
		m := deviceLine.FindStringSubmatch(line)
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

// Bytes the models leave to other programs of a pool of memory: what the settings say, otherwise the share of it, at least the floor
func (e *Engine) margin(pool int64) int64 {
	if reserve := int64(e.config.GetInt(llamacppconfig.Reserve)); reserve > 0 {
		return reserve
	}
	return max(marginFloor, int64(float64(pool)*marginShare))
}

// What this computer has to hold models in. Planning, the memory it has in all, which a download is priced against. Otherwise the memory
// free now. The graphics are the device the engine in use lists first, otherwise the first graphics processor the system names. A computer
// with none, or one whose engine is the CPU's, holds models in its own memory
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

// Budget of models held in the computer's own memory, as on Apple silicon, integrated graphics or no graphics at all: what it may use less
// the share left to the system. On Windows the memory it may still commit now caps it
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

// The first graphics processor the system names, discrete ones first. None on a computer without
func (e *Engine) firstGPU() proc.GPU {
	if gpus := proc.ReadGPUs(); len(gpus) > 0 {
		return gpus[0]
	}
	return proc.GPU{}
}

// Budget of a launch beside what other programs hold of the graphics now, the model's own bytes counted as free. The capacity budget's
// graphics share capped by it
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
