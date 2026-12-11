//go:build darwin

package proc

import (
	"context"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// readBattery reads internal battery state via IOKit (without cgo) or falls back to pmset, plus Low Power Mode state.
func readBattery() (Battery, bool) {
	b, has, read := iokitBattery()
	if !read {
		b, has = pmsetRead()
	}
	if has {
		b.Saver, _ = pmsetSaves(pmset("-g"))
	}
	return b, has
}

// pmsetRead queries battery status via pmset XML output or falls back to plain-text pmset -g batt.
func pmsetRead() (Battery, bool) {
	if b, has, read := pmsetSources(pmset("-g", "ps", "-xml")); read {
		return b, has
	}
	return pmsetBattery(pmset("-g", "batt"))
}

// pmset runs /usr/bin/pmset with a short timeout and returns stdout, or "" on failure.
func pmset(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := Helper(ctx, nil, append([]string{"/usr/bin/pmset"}, args...)...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// iokitBattery queries IOKit power sources for internal batteries. Returns read=false if IOKit could not be queried.
func iokitBattery() (b Battery, has, read bool) {
	defer func() {
		if recover() != nil {
			b, has, read = Battery{}, false, false
		}
	}()
	calls, ok := frameworks()
	if !ok {
		return Battery{}, false, false
	}
	keys := map[string]uintptr{}
	defer func() {
		for _, ref := range keys {
			purego.SyscallN(calls.release, ref)
		}
	}()
	for _, name := range []string{"Type", "Is Present", "Current Capacity", "Max Capacity", "Power Source State", "Is Charging", "Time to Empty"} {
		ref := calls.cfString(name)
		if ref == 0 {
			return Battery{}, false, false
		}
		keys[name] = ref
	}
	info, _, _ := purego.SyscallN(calls.sourcesInfo)
	if info == 0 {
		return Battery{}, false, false
	}
	defer purego.SyscallN(calls.release, info)
	list, _, _ := purego.SyscallN(calls.sourcesList, info)
	if list == 0 {
		return Battery{}, false, false
	}
	defer purego.SyscallN(calls.release, list)
	value := func(description uintptr, name string) uintptr {
		ref, _, _ := purego.SyscallN(calls.dictValue, description, keys[name])
		return ref
	}
	of := func(ref uintptr) uintptr {
		id, _, _ := purego.SyscallN(calls.typeID, ref)
		return id
	}
	number := func(description uintptr, name string) int {
		ref := value(description, name)
		if ref == 0 || of(ref) != calls.numberType {
			return -1
		}
		var n int32
		done, _, _ := purego.SyscallN(calls.numberValue, ref, cfInt32, uintptr(unsafe.Pointer(&n)))
		if done&0xff == 0 {
			return -1
		}
		return int(n)
	}
	flag := func(description uintptr, name string) (bool, bool) {
		ref := value(description, name)
		if ref == 0 || of(ref) != calls.booleanType {
			return false, false
		}
		on, _, _ := purego.SyscallN(calls.booleanValue, ref)
		return on&0xff != 0, true
	}
	text := func(description uintptr, name string) string {
		ref := value(description, name)
		if ref == 0 || of(ref) != calls.stringType {
			return ""
		}
		return calls.goString(ref, 128)
	}
	count, _, _ := purego.SyscallN(calls.arrayCount, list)
	cells := 0
	for i := range int(count) {
		source, _, _ := purego.SyscallN(calls.arrayAt, list, uintptr(i))
		description, _, _ := purego.SyscallN(calls.sourceDescription, info, source)
		if description == 0 || text(description, "Type") != "InternalBattery" {
			continue
		}
		present, told := flag(description, "Is Present")
		charging, _ := flag(description, "Is Charging")
		found, ok := powerSource(number(description, "Current Capacity"), number(description, "Max Capacity"),
			text(description, "Power Source State"), charging, number(description, "Time to Empty"), present || !told)
		if !ok {
			continue
		}
		cells++
		if !has {
			b, has = found, true
		}
	}
	b.Cells = cells
	return b, has, true
}
