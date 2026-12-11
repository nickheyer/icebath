//go:build windows

package proc

import (
	"fmt"
	"slices"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// DXGI vtable slot indices.
const (
	dxgiRelease  = 2
	dxgiGetDesc1 = 10
	dxgiEnum1    = 12
)

// DXGI_ADAPTER_FLAG_SOFTWARE.
const dxgiSoftware = 0x2

// IDXGIFactory1 interface GUID.
var dxgiFactory1 = windows.GUID{Data1: 0x770AAE78, Data2: 0xF26F, Data3: 0x4DBA, Data4: [8]byte{0xA8, 0x29, 0x25, 0x3C, 0x83, 0xD1, 0xB3, 0x87}}

// adapterDesc mirrors DXGI_ADAPTER_DESC1.
type adapterDesc struct {
	Description     [128]uint16
	VendorID        uint32
	DeviceID        uint32
	SubSysID        uint32
	Revision        uint32
	DedicatedVideo  uintptr
	DedicatedSystem uintptr
	SharedSystem    uintptr
	LuidLow         uint32
	LuidHigh        int32
	Flags           uint32
}

// comObject points to a COM vtable.
type comObject struct{ vtbl *[32]uintptr }

// call invokes a COM vtable method and returns its HRESULT.
func (o *comObject) call(slot int, args ...uintptr) int32 {
	r, _, _ := syscall.SyscallN(o.vtbl[slot], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return int32(r)
}

// Windows Display device setup class GUID.
var displayClass = windows.GUID{Data1: 0x4d36e968, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}

// systemGPUs enumerates GPUs via DXGI and enriches them with driver metadata from the registry Display class.
func systemGPUs() []GPU {
	listed := displayAdapters(displayRows())
	found := dxgiGPUs()
	if len(found) == 0 {
		return slices.DeleteFunc(listed, func(g GPU) bool { return g.Device == "" })
	}
	for i := range found {
		at := slices.IndexFunc(listed, func(g GPU) bool { return g.Vendor == found[i].Vendor && g.Device == found[i].Device })
		if at >= 0 {
			found[i].Driver, found[i].Module = listed[at].Driver, listed[at].Module
		}
	}
	return found
}

// displayRows reads up to 16 present display adapters from the Windows registry via SetupAPI.
func displayRows() []displayRow {
	rows, _ := displayRowsRead()
	return rows
}

// displayRowsRead reads up to 16 present display adapters, returning false when SetupAPI cannot list the Display device class.
func displayRowsRead() ([]displayRow, bool) {
	set, err := windows.SetupDiGetClassDevsEx(&displayClass, "", 0, windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, false
	}
	defer set.Close()
	var rows []displayRow
	for index := range 16 {
		device, err := set.EnumDeviceInfo(index)
		if err != nil {
			break
		}
		handle, err := set.OpenDevRegKey(device, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DRV, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		key := registry.Key(handle)
		value := func(of string) string {
			text, _, _ := key.GetStringValue(of)
			return text
		}
		rows = append(rows, displayRow{Key: strconv.Itoa(index), Matching: value("MatchingDeviceId"), Description: value("DriverDesc"),
			Version: value("DriverVersion"), Provider: value("ProviderName")})
		key.Close()
	}
	return rows, true
}

// dxgiGPUs enumerates hardware DXGI adapters, treating adapters with under 512 MB dedicated VRAM as shared-memory GPUs.
func dxgiGPUs() []GPU {
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	if create.Find() != nil {
		return nil
	}
	var factory *comObject
	if r, _, _ := create.Call(uintptr(unsafe.Pointer(&dxgiFactory1)), uintptr(unsafe.Pointer(&factory))); int32(r) != 0 || factory == nil {
		return nil
	}
	defer factory.call(dxgiRelease)
	var found []GPU
	for index := 0; index < 16; index++ {
		var adapter *comObject
		if factory.call(dxgiEnum1, uintptr(index), uintptr(unsafe.Pointer(&adapter))) != 0 || adapter == nil {
			break
		}
		var desc adapterDesc
		ok := adapter.call(dxgiGetDesc1, uintptr(unsafe.Pointer(&desc))) == 0
		adapter.call(dxgiRelease)
		if !ok || desc.Flags&dxgiSoftware != 0 {
			continue
		}
		gpu := GPU{Vendor: Vendor(fmt.Sprintf("%04x", desc.VendorID)), Device: fmt.Sprintf("%04x", desc.DeviceID),
			Name: windows.UTF16ToString(desc.Description[:]), Busy: -1}
		if dedicated := int64(desc.DedicatedVideo); dedicated >= 512<<20 && !n1x(desc.DeviceID<<16|desc.VendorID&0xffff) {
			gpu.Memory, gpu.Free = dedicated, dedicated
		} else {
			gpu.Shared, gpu.Memory, gpu.Free = true, int64(desc.SharedSystem), int64(desc.SharedSystem)
			if memory, ok := ReadMemory(); ok {
				gpu.Free = min(gpu.Memory, memory.Available)
			}
		}
		found = append(found, gpu)
	}
	return found
}
