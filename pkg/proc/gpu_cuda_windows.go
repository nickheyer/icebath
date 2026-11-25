//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// The CUDA driver NVIDIA's driver for Windows puts in System32
var nvcuda = windows.NewLazySystemDLL("nvcuda.dll")

// Newest CUDA the installed driver runs, as cuDriverGetVersion of its CUDA driver gives it, which starts no CUDA in the process
func cudaDriver() (string, bool) {
	get := nvcuda.NewProc("cuDriverGetVersion")
	if get.Find() != nil {
		return "", false
	}
	var code int32
	if result, _, _ := get.Call(uintptr(unsafe.Pointer(&code))); int32(result) != 0 {
		return "", false
	}
	return cudaOf(int(code))
}

// Whether the first NVIDIA processor works in the computer's memory, as the CUDA driver's integrated attribute says; this starts the
// driver in the process, so it is asked only where nvidia-smi does not settle it
func cudaIntegrated() (bool, bool) {
	start, get, attribute := nvcuda.NewProc("cuInit"), nvcuda.NewProc("cuDeviceGet"), nvcuda.NewProc("cuDeviceGetAttribute")
	if start.Find() != nil || get.Find() != nil || attribute.Find() != nil {
		return false, false
	}
	if result, _, _ := start.Call(0); int32(result) != 0 {
		return false, false
	}
	var device, value int32
	if result, _, _ := get.Call(uintptr(unsafe.Pointer(&device)), 0); int32(result) != 0 {
		return false, false
	}
	if result, _, _ := attribute.Call(uintptr(unsafe.Pointer(&value)), cudaAttributeIntegrated, uintptr(device)); int32(result) != 0 {
		return false, false
	}
	return value != 0, true
}
