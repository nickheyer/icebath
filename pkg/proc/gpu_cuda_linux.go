//go:build linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime

package proc

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// libcuda loads libcuda.so once via purego, including the WSL driver path.
var libcuda = sync.OnceValues(func() (uintptr, bool) {
	for _, name := range []string{"libcuda.so.1", "libcuda.so", "/usr/lib/wsl/lib/libcuda.so.1"} {
		if handle, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL); err == nil {
			return handle, true
		}
	}
	return 0, false
})

// cudaDriver queries cuDriverGetVersion without initializing a CUDA context.
func cudaDriver() (version string, ok bool) {
	defer func() {
		if recover() != nil {
			version, ok = "", false
		}
	}()
	handle, ok := libcuda()
	if !ok {
		return "", false
	}
	get, err := purego.Dlsym(handle, "cuDriverGetVersion")
	if err != nil || get == 0 {
		return "", false
	}
	var code int32
	if result, _, _ := purego.SyscallN(get, uintptr(unsafe.Pointer(&code))); int32(result) != 0 {
		return "", false
	}
	return cudaOf(int(code))
}

// cudaIntegrated checks CU_DEVICE_ATTRIBUTE_INTEGRATED on device 0 (initializes CUDA in-process).
func cudaIntegrated() (integrated, ok bool) {
	defer func() {
		if recover() != nil {
			integrated, ok = false, false
		}
	}()
	handle, ok := libcuda()
	if !ok {
		return false, false
	}
	var calls [3]uintptr
	for i, name := range []string{"cuInit", "cuDeviceGet", "cuDeviceGetAttribute"} {
		address, err := purego.Dlsym(handle, name)
		if err != nil || address == 0 {
			return false, false
		}
		calls[i] = address
	}
	if result, _, _ := purego.SyscallN(calls[0], 0); int32(result) != 0 {
		return false, false
	}
	var device, attribute int32
	if result, _, _ := purego.SyscallN(calls[1], uintptr(unsafe.Pointer(&device)), 0); int32(result) != 0 {
		return false, false
	}
	if result, _, _ := purego.SyscallN(calls[2], uintptr(unsafe.Pointer(&attribute)), cudaAttributeIntegrated, uintptr(device)); int32(result) != 0 {
		return false, false
	}
	return attribute != 0, true
}
