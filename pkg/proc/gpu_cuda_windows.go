//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// NVIDIA CUDA driver DLL in System32.
var nvcuda = windows.NewLazySystemDLL("nvcuda.dll")

// cudaDriver queries cuDriverGetVersion without initializing a CUDA context.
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

// cudaIntegrated checks CU_DEVICE_ATTRIBUTE_INTEGRATED on device 0 (initializes CUDA in-process).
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
