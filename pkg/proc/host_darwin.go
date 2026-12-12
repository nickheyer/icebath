//go:build darwin

package proc

import (
	"encoding/binary"
	"runtime"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"
)

// pciDisplayClass is the PCI base class of display controllers.
const pciDisplayClass = 0x03

// pciDevicesMost bounds how many IOPCIDevice entries are read.
const pciDevicesMost = 256

// nativeArch reports arm64 for an amd64 process that Rosetta translates.
func nativeArch(process string) string {
	if process == "amd64" {
		if translated, err := unix.SysctlUint32("sysctl.proc_translated"); err == nil && translated == 1 {
			return "arm64"
		}
	}
	return process
}

// hostCPU reads the CPU brand string, and the vendor of Intel Macs (Apple silicon is designed by Apple).
func hostCPU(native string) (string, string) {
	model, _ := unix.Sysctl("machdep.cpu.brand_string")
	if native == "arm64" {
		return strings.TrimSpace(model), "Apple"
	}
	vendor, _ := unix.Sysctl("machdep.cpu.vendor")
	return strings.TrimSpace(model), strings.TrimSpace(vendor)
}

// hostRAM reads hw.memsize.
func hostRAM() int64 {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return int64(total)
}

// gpuClass reports Apple silicon by architecture, and the PCI display controllers IOKit lists on Intel Macs.
func gpuClass(native string) string {
	if native == "arm64" {
		return GPUAppleSilicon
	}
	devices, ok := pciDisplays()
	if !ok {
		return GPUUnknown
	}
	vendors := make([]string, 0, len(devices))
	for _, device := range devices {
		vendors = append(vendors, device.vendor)
	}
	return classifyGPUVendors(vendors)
}

// nvidiaGPUList is empty on macOS, which has no NVIDIA driver to name GPUs.
func nvidiaGPUList() []NvidiaGPU {
	return nil
}

// osRelease returns the macOS product version; the kernel release is the Darwin version, not the macOS one.
func osRelease() string {
	if version, err := unix.Sysctl("kern.osproductversion"); err == nil && strings.TrimSpace(version) != "" {
		return strings.TrimSpace(version)
	}
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return ""
	}
	return unix.ByteSliceToString(name.Release[:])
}

// windowsSession reports no session off Windows.
func windowsSession() (uint32, bool) {
	return 0, false
}

// interactive is always true: a macOS process can reach the logged-in user's session.
func interactive() bool {
	return true
}

// inWSL is false off Linux.
func inWSL() bool {
	return false
}

// pciDisplay is one PCI display controller from the IOKit registry.
type pciDisplay struct {
	// Four lowercase hex digits of the vendor and device IDs, empty when unreadable.
	vendor, device string
	// Model name from the device's model property.
	model string
	// Dedicated video memory in bytes, 0 when IOKit does not report it.
	vram int64
}

// data copies the bytes of a CFData property and releases it, or returns nil for a missing or non-data value.
func (c foundationCalls) data(ref uintptr) []byte {
	if ref == 0 {
		return nil
	}
	defer purego.SyscallN(c.release, ref)
	if id, _, _ := purego.SyscallN(c.typeID, ref); id != c.dataType {
		return nil
	}
	size, _, _ := purego.SyscallN(c.dataLength, ref)
	at, _, _ := purego.SyscallN(c.dataBytes, ref)
	if size == 0 || at == 0 {
		return nil
	}
	return append([]byte(nil), unsafe.Slice(*(**byte)(unsafe.Pointer(&at)), int(size))...)
}

// number reads a CFNumber property as int64 and releases it, returning false for a missing or non-number value.
func (c foundationCalls) number(ref uintptr) (int64, bool) {
	if ref == 0 {
		return 0, false
	}
	defer purego.SyscallN(c.release, ref)
	if id, _, _ := purego.SyscallN(c.typeID, ref); id != c.numberType {
		return 0, false
	}
	var n int64
	done, _, _ := purego.SyscallN(c.numberValue, ref, cfInt64, uintptr(unsafe.Pointer(&n)))
	return n, done&0xff != 0
}

// littleEndian decodes up to 8 little-endian bytes.
func littleEndian(raw []byte) uint64 {
	var buf [8]byte
	copy(buf[:], raw)
	return binary.LittleEndian.Uint64(buf[:])
}

// pciDisplays lists the PCI display controllers in the IOKit registry, or false when IOKit cannot be read. Apple silicon has none.
func pciDisplays() (devices []pciDisplay, ok bool) {
	defer func() {
		if recover() != nil {
			devices, ok = nil, false
		}
	}()
	calls, loaded := frameworks()
	if !loaded {
		return nil, false
	}
	name := append([]byte("IOPCIDevice"), 0)
	matching, _, _ := purego.SyscallN(calls.matching, uintptr(unsafe.Pointer(&name[0])))
	runtime.KeepAlive(name)
	if matching == 0 {
		return nil, false
	}
	var iterator uint32
	// The matching dictionary is consumed by the call. Port 0 is kIOMainPortDefault.
	if result, _, _ := purego.SyscallN(calls.matchingServices, 0, matching, uintptr(unsafe.Pointer(&iterator))); result != 0 {
		return nil, false
	}
	defer purego.SyscallN(calls.objectRelease, uintptr(iterator))
	keys := map[string]uintptr{}
	defer func() {
		for _, ref := range keys {
			if ref != 0 {
				purego.SyscallN(calls.release, ref)
			}
		}
	}()
	for _, key := range []string{"class-code", "vendor-id", "device-id", "model", "VRAM,totalMB", "VRAM,totalsize"} {
		ref := calls.cfString(key)
		if ref == 0 {
			return nil, false
		}
		keys[key] = ref
	}
	devices = []pciDisplay{}
	for range pciDevicesMost {
		entry, _, _ := purego.SyscallN(calls.iteratorNext, uintptr(iterator))
		if entry == 0 {
			break
		}
		read := func(key string) uintptr {
			ref, _, _ := purego.SyscallN(calls.property, entry, keys[key], 0, 0)
			return ref
		}
		class := calls.data(read("class-code"))
		if len(class) == 0 || littleEndian(class)>>16 != pciDisplayClass {
			purego.SyscallN(calls.objectRelease, entry)
			continue
		}
		device := pciDisplay{}
		if vendor := calls.data(read("vendor-id")); len(vendor) > 0 {
			device.vendor = hex4(littleEndian(vendor))
		}
		if id := calls.data(read("device-id")); len(id) > 0 {
			device.device = hex4(littleEndian(id))
		}
		model, _, _ := strings.Cut(string(calls.data(read("model"))), "\x00")
		device.model = strings.TrimSpace(model)
		if mb, ok := calls.number(read("VRAM,totalMB")); ok && mb > 0 {
			device.vram = mb << 20
		} else if size := calls.data(read("VRAM,totalsize")); len(size) > 0 {
			device.vram = int64(littleEndian(size))
		}
		purego.SyscallN(calls.objectRelease, entry)
		devices = append(devices, device)
	}
	return devices, true
}

// hex4 formats the low 16 bits of id as four lowercase hex digits.
func hex4(id uint64) string {
	const digits = "0123456789abcdef"
	id &= 0xffff
	return string([]byte{digits[id>>12&0xf], digits[id>>8&0xf], digits[id>>4&0xf], digits[id&0xf]})
}

// osLocale returns the first preferred UI language from CoreFoundation.
func osLocale() (locale string) {
	defer func() {
		if recover() != nil {
			locale = ""
		}
	}()
	calls, ok := frameworks()
	if !ok {
		return ""
	}
	languages, _, _ := purego.SyscallN(calls.preferredLanguages)
	if languages == 0 {
		return ""
	}
	defer purego.SyscallN(calls.release, languages)
	if count, _, _ := purego.SyscallN(calls.arrayCount, languages); int(count) < 1 {
		return ""
	}
	first, _, _ := purego.SyscallN(calls.arrayAt, languages, 0)
	if first == 0 {
		return ""
	}
	return calls.goString(first, 256)
}
