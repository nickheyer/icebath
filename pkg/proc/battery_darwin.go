//go:build darwin

package proc

import (
	"context"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The internal battery as IOKit's power sources describe it, read without cgo, otherwise as pmset, which every macOS has, tells it; and
// whether Low Power Mode is on. None on a Mac without one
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

// What pmset says of the internal batteries: the property lists of pmset -g ps -xml, IOKit's own keys, otherwise the lines of pmset -g batt
func pmsetRead() (Battery, bool) {
	if b, has, read := pmsetSources(pmset("-g", "ps", "-xml")); read {
		return b, has
	}
	return pmsetBattery(pmset("-g", "batt"))
}

// What /usr/bin/pmset prints with the arguments within a few seconds, empty when it fails
func pmset(args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := Helper(ctx, nil, append([]string{"/usr/bin/pmset"}, args...)...).Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// CFString encoding of UTF-8 and the CFNumber type of a signed 32-bit number, as CoreFoundation's headers give them
const (
	cfUTF8  = 0x08000100
	cfInt32 = 3
)

// The functions of CoreFoundation and IOKit the battery is read with, by their addresses
type powerCalls struct {
	stringCreate, stringValue, arrayCount, arrayAt, dictValue, numberValue, booleanValue, typeID, release uintptr
	numberType, booleanType, stringType                                                                   uintptr
	sourcesInfo, sourcesList, sourceDescription                                                           uintptr
}

// The functions as loaded once, false when a framework or one of them can't be
var powerFrameworks = sync.OnceValues(func() (powerCalls, bool) {
	foundation, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return powerCalls{}, false
	}
	iokit, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return powerCalls{}, false
	}
	var calls powerCalls
	for _, want := range []struct {
		library uintptr
		name    string
		into    *uintptr
	}{
		{foundation, "CFStringCreateWithCString", &calls.stringCreate}, {foundation, "CFStringGetCString", &calls.stringValue},
		{foundation, "CFArrayGetCount", &calls.arrayCount}, {foundation, "CFArrayGetValueAtIndex", &calls.arrayAt},
		{foundation, "CFDictionaryGetValue", &calls.dictValue}, {foundation, "CFNumberGetValue", &calls.numberValue},
		{foundation, "CFBooleanGetValue", &calls.booleanValue}, {foundation, "CFGetTypeID", &calls.typeID},
		{foundation, "CFRelease", &calls.release}, {iokit, "IOPSCopyPowerSourcesInfo", &calls.sourcesInfo},
		{iokit, "IOPSCopyPowerSourcesList", &calls.sourcesList}, {iokit, "IOPSGetPowerSourceDescription", &calls.sourceDescription},
	} {
		address, err := purego.Dlsym(want.library, want.name)
		if err != nil || address == 0 {
			return powerCalls{}, false
		}
		*want.into = address
	}
	for _, want := range []struct {
		name string
		into *uintptr
	}{{"CFNumberGetTypeID", &calls.numberType}, {"CFBooleanGetTypeID", &calls.booleanType}, {"CFStringGetTypeID", &calls.stringType}} {
		address, err := purego.Dlsym(foundation, want.name)
		if err != nil || address == 0 {
			return powerCalls{}, false
		}
		*want.into, _, _ = purego.SyscallN(address)
	}
	return calls, true
})

// The first internal battery of IOKit's power sources and how many there are. Read false when IOKit could not be asked, so pmset is
func iokitBattery() (b Battery, has, read bool) {
	defer func() {
		if recover() != nil {
			b, has, read = Battery{}, false, false
		}
	}()
	calls, ok := powerFrameworks()
	if !ok {
		return Battery{}, false, false
	}
	key := func(name string) uintptr {
		text := append([]byte(name), 0)
		ref, _, _ := purego.SyscallN(calls.stringCreate, 0, uintptr(unsafe.Pointer(&text[0])), cfUTF8)
		runtime.KeepAlive(text)
		return ref
	}
	keys := map[string]uintptr{}
	defer func() {
		for _, ref := range keys {
			purego.SyscallN(calls.release, ref)
		}
	}()
	for _, name := range []string{"Type", "Is Present", "Current Capacity", "Max Capacity", "Power Source State", "Is Charging", "Time to Empty"} {
		ref := key(name)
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
		buf := make([]byte, 128)
		done, _, _ := purego.SyscallN(calls.stringValue, ref, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), cfUTF8)
		if done&0xff == 0 {
			return ""
		}
		for i, c := range buf {
			if c == 0 {
				return string(buf[:i])
			}
		}
		return string(buf)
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
