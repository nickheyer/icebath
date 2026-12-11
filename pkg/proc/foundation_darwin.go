//go:build darwin

package proc

import (
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// CoreFoundation constants for UTF-8 CFString encoding and the signed 32-bit and 64-bit CFNumber types.
const (
	cfUTF8  = 0x08000100
	cfInt32 = 3
	cfInt64 = 4
)

// foundationCalls holds the CoreFoundation and IOKit symbol addresses that battery and host facts call, resolved without cgo.
type foundationCalls struct {
	stringCreate, stringValue, typeID, release, arrayCount, arrayAt, dictValue, numberValue, booleanValue uintptr
	dataLength, dataBytes, preferredLanguages                                                             uintptr
	// Type IDs of CFNumber, CFBoolean, CFString and CFData.
	numberType, booleanType, stringType, dataType uintptr
	// IOKit power sources.
	sourcesInfo, sourcesList, sourceDescription uintptr
	// IOKit registry.
	matching, matchingServices, iteratorNext, property, objectRelease uintptr
}

// frameworks loads the CoreFoundation and IOKit symbols once, returning false when either framework or a symbol is unavailable.
var frameworks = sync.OnceValues(func() (foundationCalls, bool) {
	cf, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return foundationCalls{}, false
	}
	iokit, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return foundationCalls{}, false
	}
	var calls foundationCalls
	for _, want := range []struct {
		library uintptr
		name    string
		into    *uintptr
	}{
		{cf, "CFStringCreateWithCString", &calls.stringCreate}, {cf, "CFStringGetCString", &calls.stringValue},
		{cf, "CFGetTypeID", &calls.typeID}, {cf, "CFRelease", &calls.release}, {cf, "CFArrayGetCount", &calls.arrayCount},
		{cf, "CFArrayGetValueAtIndex", &calls.arrayAt}, {cf, "CFDictionaryGetValue", &calls.dictValue},
		{cf, "CFNumberGetValue", &calls.numberValue}, {cf, "CFBooleanGetValue", &calls.booleanValue},
		{cf, "CFDataGetLength", &calls.dataLength}, {cf, "CFDataGetBytePtr", &calls.dataBytes},
		{cf, "CFLocaleCopyPreferredLanguages", &calls.preferredLanguages},
		{iokit, "IOPSCopyPowerSourcesInfo", &calls.sourcesInfo}, {iokit, "IOPSCopyPowerSourcesList", &calls.sourcesList},
		{iokit, "IOPSGetPowerSourceDescription", &calls.sourceDescription},
		{iokit, "IOServiceMatching", &calls.matching}, {iokit, "IOServiceGetMatchingServices", &calls.matchingServices},
		{iokit, "IOIteratorNext", &calls.iteratorNext}, {iokit, "IORegistryEntryCreateCFProperty", &calls.property},
		{iokit, "IOObjectRelease", &calls.objectRelease},
	} {
		address, err := purego.Dlsym(want.library, want.name)
		if err != nil || address == 0 {
			return foundationCalls{}, false
		}
		*want.into = address
	}
	for _, want := range []struct {
		name string
		into *uintptr
	}{
		{"CFNumberGetTypeID", &calls.numberType}, {"CFBooleanGetTypeID", &calls.booleanType}, {"CFStringGetTypeID", &calls.stringType},
		{"CFDataGetTypeID", &calls.dataType},
	} {
		address, err := purego.Dlsym(cf, want.name)
		if err != nil || address == 0 {
			return foundationCalls{}, false
		}
		*want.into, _, _ = purego.SyscallN(address)
	}
	return calls, true
})

// cfString creates a CFString for text that the caller releases, or 0.
func (c foundationCalls) cfString(text string) uintptr {
	bytes := append([]byte(text), 0)
	ref, _, _ := purego.SyscallN(c.stringCreate, 0, uintptr(unsafe.Pointer(&bytes[0])), cfUTF8)
	runtime.KeepAlive(bytes)
	return ref
}

// goString copies a CFString of at most size bytes into Go, or returns "" when it does not fit.
func (c foundationCalls) goString(ref uintptr, size int) string {
	buf := make([]byte, size)
	if done, _, _ := purego.SyscallN(c.stringValue, ref, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), cfUTF8); done&0xff == 0 {
		return ""
	}
	text, _, _ := strings.Cut(string(buf), "\x00")
	return text
}
