//go:build linux && !android && !386 && !arm && (cgo || amd64 || arm64 || loong64 || ppc64le || riscv64) && !faketime

package proc

import (
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The CUDA driver of NVIDIA's Linux driver, loaded once through purego as it is first asked, WSL's where the driver of Windows serves it;
// false where none is installed
var libcuda = sync.OnceValues(func() (uintptr, bool) {
	for _, name := range []string{"libcuda.so.1", "libcuda.so", "/usr/lib/wsl/lib/libcuda.so.1"} {
		if handle, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL); err == nil {
			return handle, true
		}
	}
	return 0, false
})

// Newest CUDA the installed driver runs, as cuDriverGetVersion of its CUDA driver gives it, which starts no CUDA in the process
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

// Whether the first NVIDIA processor works in the computer's memory, as the CUDA driver's integrated attribute says. This starts the
// driver in the process, so it is asked only where nvidia-smi does not settle it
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
